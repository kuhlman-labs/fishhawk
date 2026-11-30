package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
)

// Gate-container module-seed retry (#5810). The host-side `go mod download`
// that seeds a container gate's module cache can fail on a TRANSIENT
// module-proxy transport error (run 1c207c6a: an HTTP/2 stream
// INTERNAL_ERROR from proxy.golang.org). Such a failure says nothing about
// the tree, so the seed is re-run at most gateSeedMaxRetries times with a
// backoff, inside the SAME total seed budget (gateSeedTimeout). A
// deterministic failure — the checkout's own metadata refused
// (gateiso.ErrSeedCheckout), an offline DNS lookup, a proxy 4xx, the seed's
// own deadline — is never retried. A failure that survives the retries is
// still gateUnavailable (category C) at the classifying gates.

// gateSeedMaxRetries bounds the seed RE-RUNS after the first attempt.
const gateSeedMaxRetries = 2

// gateSeedMinAttempt is the floor a re-run's remaining budget must clear:
// a re-run is never started with less, and never with a timeout <= 0
// (SeedModCache reads a zero timeout as "no bound").
const gateSeedMinAttempt = time.Second

// gateSeedRetryBackoff is the wait before re-run N (index min(N-1, len-1)).
// A package var SOLELY so tests can zero or lengthen it.
var gateSeedRetryBackoff = []time.Duration{2 * time.Second, 5 * time.Second}

// seedNonTransientMarkers are failure texts that are NEVER retried, even when
// a transient class also appears in the same text: the seed's own deadline
// (`signal: killed`, `context deadline exceeded`), an offline DNS lookup and
// the module-content refusals cmd/go reports.
var seedNonTransientMarkers = []string{
	"signal: killed",
	"context deadline exceeded",
	"no such host",
	"unknown revision",
	"invalid version",
	"checksum mismatch",
}

// seedProxyStatusRe matches cmd/go's HTTPError rendering
// (`reading <url>: <code> <status>`); group 1 is the status class digit.
var seedProxyStatusRe = regexp.MustCompile(`reading \S+: ([45])\d\d `)

// seedTransientSignature classifies a seed failure: it returns the transient
// signature class, or "" when the failure is not transient. Exclusions win:
// a checkout-metadata refusal, a non-empty destination, any non-transient
// marker or any proxy 4xx returns "" before any transient class is matched.
func seedTransientSignature(err error) string {
	if err == nil || errors.Is(err, gateiso.ErrSeedCheckout) || errors.Is(err, gateiso.ErrDestinationNotEmpty) {
		return ""
	}
	msg := err.Error()
	for _, marker := range seedNonTransientMarkers {
		if strings.Contains(msg, marker) {
			return ""
		}
	}
	has5xx := false
	for _, m := range seedProxyStatusRe.FindAllStringSubmatch(msg, -1) {
		if m[1] == "4" {
			return ""
		}
		has5xx = true
	}
	switch {
	case strings.Contains(msg, "stream error: stream ID") && strings.Contains(msg, "INTERNAL_ERROR"):
		return "http2_stream_internal_error"
	case strings.Contains(msg, "connection reset by peer"):
		return "connection_reset"
	case has5xx:
		return "proxy_http_5xx"
	case strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "net/http: TLS handshake timeout"),
		strings.Contains(msg, "net/http: timeout awaiting response headers"):
		return "network_timeout"
	}
	return ""
}

// seedRetryPersisted wraps the last seed error once the retries or the
// shared budget are spent; %w keeps errors.Is working on the seed error.
func seedRetryPersisted(seedErr error, sig string, attempts int) error {
	return fmt.Errorf("%w (transient %s persisted through %d attempts)", seedErr, sig, attempts)
}

// seedModCacheWithRetry runs the host-side module-cache seed into vc for dir,
// re-running it on a transient proxy transport failure. Every attempt shares
// budget: the first gets all of it, each re-run what is left, recomputed
// immediately before the call; a re-run is skipped once fewer than
// gateSeedMinAttempt remain. Before each re-run the partly filled module
// cache is emptied in place (SeedModCache refuses a non-empty destination)
// and the backoff is waited out; a cancelled ctx ends the wait at once with
// the last seed error.
func (s *gateIsolationState) seedModCacheWithRetry(ctx context.Context, dir string, vc *gateiso.VisibleCaches, sanitizedEnv []string, budget time.Duration) error {
	start := time.Now()
	remaining := budget
	for attempt := 0; ; attempt++ {
		_, seedErr := seedModCacheFn(ctx, nil, dir, "", vc, sanitizedEnv, remaining)
		if seedErr == nil {
			return nil
		}
		sig := seedTransientSignature(seedErr)
		if sig == "" || ctx.Err() != nil {
			return seedErr
		}
		attempts := attempt + 1
		backoff := gateSeedRetryBackoff[min(attempt, len(gateSeedRetryBackoff)-1)]
		if attempt >= gateSeedMaxRetries || budget-time.Since(start) <= backoff {
			return seedRetryPersisted(seedErr, sig, attempts)
		}
		s.logEvent(`{"event":"gate_seed_retry","attempt":%d,"max_retries":%d,"signature":%q,"backoff_ms":%d}`,
			attempts, gateSeedMaxRetries, sig, backoff.Milliseconds())
		if err := vc.ResetGoModCache(); err != nil {
			return fmt.Errorf("%w; reset module cache for re-run: %v", seedErr, err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return seedErr
		case <-timer.C:
		}
		remaining = budget - time.Since(start)
		if remaining < gateSeedMinAttempt {
			return seedRetryPersisted(seedErr, sig, attempts)
		}
	}
}
