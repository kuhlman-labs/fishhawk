package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// fakeMintClient is a mutex-guarded mcpTokenClient. Its OWN lock guards every
// counter so a -race verdict in the concurrency test is attributable to the
// source under test, never to the fake (#2586).
type fakeMintClient struct {
	mu        sync.Mutex
	calls     []string // ordered: "issue_key" / "fetch_mcp_token"
	issueErr  error
	fetchErr  error
	mints     int
	keyExpiry time.Time
	// tokenTTL is added to now() for each minted token's ExpiresAt. Zero makes
	// every minted token immediately due for refresh again.
	tokenTTL time.Duration
	now      func() time.Time
	// ctxErrs records ctx.Err() as observed inside each client call.
	ctxErrs []error
}

func (f *fakeMintClient) IssueKey(ctx context.Context, _ string, _ time.Duration) (*upload.IssuedKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "issue_key")
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	if f.issueErr != nil {
		return nil, f.issueErr
	}
	return &upload.IssuedKey{PrivateKey: make([]byte, 64), ExpiresAt: f.keyExpiry}, nil
}

func (f *fakeMintClient) FetchMCPToken(ctx context.Context, _ upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "fetch_mcp_token")
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	f.mints++
	return &upload.FetchMCPTokenResult{
		Token:     fmt.Sprintf("fhm_refreshed_%d", f.mints),
		TokenID:   fmt.Sprintf("tid-%d", f.mints),
		ExpiresAt: f.now().Add(f.tokenTTL),
	}, nil
}

func (f *fakeMintClient) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeMintClient) count(kind string) int {
	n := 0
	for _, c := range f.callLog() {
		if c == kind {
			n++
		}
	}
	return n
}

var mintEpoch = time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)

// newTestTokenSource seeds a source at mintEpoch whose token expires at
// tokenExpiry and whose key expires at keyExpiry. Minted keys are fresh for an
// hour; minted tokens use tokenTTL.
func newTestTokenSource(token string, tokenExpiry, keyExpiry time.Time, tokenTTL time.Duration) (*mcpTokenSource, *fakeMintClient, *bytes.Buffer) {
	now := func() time.Time { return mintEpoch }
	fc := &fakeMintClient{keyExpiry: mintEpoch.Add(time.Hour), tokenTTL: tokenTTL, now: now}
	var log bytes.Buffer
	s := newMCPTokenSource(fc, "run-1", token, tokenExpiry,
		&upload.IssuedKey{PrivateKey: make([]byte, 64), ExpiresAt: keyExpiry}, &log)
	s.now = now
	return s, fc, &log
}

// newExpiredTokenSource is the consumer-seam fixture: the stored token is
// EXPIRED by construction and every mint returns a new, distinct bearer that is
// itself immediately due again — so successive bearer() calls yield
// fhm_refreshed_1, fhm_refreshed_2, … and a per-call read is observable.
func newExpiredTokenSource() (*mcpTokenSource, *fakeMintClient) {
	s, fc, _ := newTestTokenSource("fhm_expired", mintEpoch.Add(-time.Minute), mintEpoch.Add(time.Hour), 0)
	return s, fc
}

// (1) nil source / empty token → "" and zero client calls (ADR-050 posture).
func TestMCPTokenSource_NoTokenNeverMints(t *testing.T) {
	var nilSrc *mcpTokenSource
	if got := nilSrc.bearer(context.Background()); got != "" {
		t.Fatalf("nil source bearer = %q, want empty", got)
	}
	s, fc, log := newTestTokenSource("", mintEpoch.Add(-time.Hour), mintEpoch.Add(-time.Hour), time.Hour)
	if got := s.bearer(context.Background()); got != "" {
		t.Fatalf("empty-token bearer = %q, want empty", got)
	}
	if calls := fc.callLog(); len(calls) != 0 {
		t.Fatalf("empty-token source made client calls %v, want none", calls)
	}
	if log.Len() != 0 {
		t.Fatalf("empty-token source logged %q, want nothing", log.String())
	}
	// freshMCPToken on a config with no source returns the fallback verbatim.
	if got := (config{}).freshMCPToken(context.Background(), "fhm_orig"); got != "fhm_orig" {
		t.Fatalf("nil-source freshMCPToken = %q, want fhm_orig", got)
	}
}

// (2) token outside the skew window → unchanged, zero calls.
func TestMCPTokenSource_FreshTokenNoNetwork(t *testing.T) {
	s, fc, _ := newTestTokenSource("fhm_fresh", mintEpoch.Add(mcpTokenRefreshSkew+time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	for i := 0; i < 3; i++ {
		if got := s.bearer(context.Background()); got != "fhm_fresh" {
			t.Fatalf("bearer = %q, want fhm_fresh", got)
		}
	}
	if calls := fc.callLog(); len(calls) != 0 {
		t.Fatalf("fresh token made client calls %v, want none", calls)
	}
}

// (3) inside the skew window with a fresh key → exactly one FetchMCPToken,
// zero IssueKey, a DIFFERENT token, mcp_token_refreshed logged.
func TestMCPTokenSource_RefreshWithFreshKey(t *testing.T) {
	s, fc, log := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	got := s.bearer(context.Background())
	if got != "fhm_refreshed_1" {
		t.Fatalf("bearer = %q, want fhm_refreshed_1", got)
	}
	if n := fc.count("fetch_mcp_token"); n != 1 {
		t.Fatalf("FetchMCPToken calls = %d, want 1", n)
	}
	if n := fc.count("issue_key"); n != 0 {
		t.Fatalf("IssueKey calls = %d, want 0", n)
	}
	if !strings.Contains(log.String(), `"event":"mcp_token_refreshed"`) {
		t.Fatalf("log missing mcp_token_refreshed: %q", log.String())
	}
	// The refreshed token is now fresh: a second call costs nothing.
	if again := s.bearer(context.Background()); again != got {
		t.Fatalf("second bearer = %q, want %q", again, got)
	}
	if n := fc.count("fetch_mcp_token"); n != 1 {
		t.Fatalf("FetchMCPToken calls after second bearer = %d, want 1", n)
	}
}

// (4) key ALSO inside its window → IssueKey observed BEFORE FetchMCPToken.
func TestMCPTokenSource_StaleKeyReissuedFirst(t *testing.T) {
	s, fc, _ := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Minute), time.Hour)
	if got := s.bearer(context.Background()); got != "fhm_refreshed_1" {
		t.Fatalf("bearer = %q, want fhm_refreshed_1", got)
	}
	want := []string{"issue_key", "fetch_mcp_token"}
	if calls := fc.callLog(); strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("call order = %v, want %v", calls, want)
	}
}

// (5) IssueKey error → stale token, degraded logged, FetchMCPToken never called.
func TestMCPTokenSource_IssueKeyErrorDegrades(t *testing.T) {
	s, fc, log := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Minute), time.Hour)
	fc.issueErr = errors.New("backend down")
	if got := s.bearer(context.Background()); got != "fhm_old" {
		t.Fatalf("bearer = %q, want stale fhm_old", got)
	}
	if n := fc.count("fetch_mcp_token"); n != 0 {
		t.Fatalf("FetchMCPToken calls = %d, want 0", n)
	}
	if !strings.Contains(log.String(), `"event":"mcp_token_refresh_degraded"`) || !strings.Contains(log.String(), `"step":"issue_key"`) {
		t.Fatalf("log missing issue_key degrade: %q", log.String())
	}
}

// (6) FetchMCPToken error → stale token, degraded logged.
func TestMCPTokenSource_FetchErrorDegrades(t *testing.T) {
	s, fc, log := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	fc.fetchErr = errors.New(refreshCanary)
	if got := s.bearer(context.Background()); got != "fhm_old" {
		t.Fatalf("bearer = %q, want stale fhm_old", got)
	}
	if strings.Contains(log.String(), refreshCanary) || !strings.Contains(log.String(), `"event":"mcp_token_refresh_degraded"`) || !strings.Contains(log.String(), `"step":"fetch_mcp_token"`) {
		t.Fatal("unsafe or missing fetch diagnostic")
	}
	if !s.nextAttempt.Equal(mintEpoch.Add(mcpTokenRefreshRetryInterval)) {
		t.Fatalf("nextAttempt = %v, want now+retry interval", s.nextAttempt)
	}
}

// (7) a second bearer() inside the retry interval after a failure → zero
// additional calls; once the interval passes, it retries.
func TestMCPTokenSource_BackoffAfterFailure(t *testing.T) {
	s, fc, _ := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	fc.fetchErr = errors.New("boom")
	_ = s.bearer(context.Background())
	before := len(fc.callLog())
	s.now = func() time.Time { return mintEpoch.Add(mcpTokenRefreshRetryInterval - time.Second) }
	if got := s.bearer(context.Background()); got != "fhm_old" {
		t.Fatalf("bearer in backoff = %q, want fhm_old", got)
	}
	if after := len(fc.callLog()); after != before {
		t.Fatalf("client calls inside backoff: %d → %d, want none", before, after)
	}
	fc.mu.Lock()
	fc.fetchErr = nil
	fc.mu.Unlock()
	s.now = func() time.Time { return mintEpoch.Add(mcpTokenRefreshRetryInterval) }
	if got := s.bearer(context.Background()); got != "fhm_refreshed_1" {
		t.Fatalf("bearer after backoff = %q, want fhm_refreshed_1", got)
	}
	if !s.nextAttempt.IsZero() {
		t.Fatalf("nextAttempt not cleared after success: %v", s.nextAttempt)
	}
}

// (8) 16 concurrent callers on a due token → exactly one mint, race-clean.
func TestMCPTokenSource_ConcurrentCallersMintOnce(t *testing.T) {
	s, fc, _ := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]string, 16)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = s.bearer(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()
	if n := fc.count("fetch_mcp_token"); n != 1 {
		t.Fatalf("FetchMCPToken calls = %d, want exactly 1", n)
	}
	for i, r := range results {
		if r != "fhm_refreshed_1" {
			t.Fatalf("caller %d got %q, want fhm_refreshed_1", i, r)
		}
	}
}

// Approval condition 2: a pre-cancelled CALLER context must not fail the
// refresh — the mint runs under a detached, bounded context — and no backoff
// is stamped.
func TestMCPTokenSource_CancelledCallerCtxStillRefreshes(t *testing.T) {
	s, fc, log := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Minute), time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := s.bearer(ctx); got != "fhm_refreshed_1" {
		t.Fatalf("bearer with cancelled caller ctx = %q, want fhm_refreshed_1 (log %q)", got, log.String())
	}
	if !s.nextAttempt.IsZero() {
		t.Fatalf("backoff stamped on a caller cancellation: nextAttempt = %v", s.nextAttempt)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	for i, err := range fc.ctxErrs {
		if err != nil {
			t.Fatalf("client call %d (%s) observed ctx.Err() = %v; the mint context must be detached", i, fc.calls[i], err)
		}
	}
}

// The mint context carries the named bound.
func TestMCPTokenSource_MintContextIsBounded(t *testing.T) {
	if mcpTokenRefreshTimeout != 15*time.Second {
		t.Fatalf("mcpTokenRefreshTimeout = %v, want 15s (approval condition 1)", mcpTokenRefreshTimeout)
	}
	s, _, _ := newTestTokenSource("fhm_old", mintEpoch.Add(time.Minute), mintEpoch.Add(time.Hour), time.Hour)
	dc := &deadlineCapturingClient{}
	s.client = dc
	_ = s.bearer(context.Background())
	if !dc.hadDeadline {
		t.Fatal("mint context carried no deadline; want mcpTokenRefreshTimeout bound")
	}
	if dc.remaining > mcpTokenRefreshTimeout {
		t.Fatalf("mint deadline %v exceeds mcpTokenRefreshTimeout", dc.remaining)
	}
}

type deadlineCapturingClient struct {
	hadDeadline bool
	remaining   time.Duration
}

func (d *deadlineCapturingClient) IssueKey(context.Context, string, time.Duration) (*upload.IssuedKey, error) {
	return nil, errors.New("unused")
}

func (d *deadlineCapturingClient) FetchMCPToken(ctx context.Context, _ upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error) {
	dl, ok := ctx.Deadline()
	d.hadDeadline = ok
	d.remaining = time.Until(dl)
	return &upload.FetchMCPTokenResult{Token: "fhm_new", ExpiresAt: mintEpoch.Add(time.Hour)}, nil
}

const (
	refreshRun       = "11111111-2222-3333-4444-555555555555"
	refreshStage     = "22222222-3333-4444-5555-666666666666"
	refreshAttempt   = "dispatch/1 "
	refreshBase      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	refreshCanary    = "private-response-detail"
	refreshDrop      = -1
	refreshMalformed = -2
	refreshSlow      = -3
)

// refreshPeer accepts only the last issued bearer for ordinary operations.
// Even a 201 to a bound request can be from a legacy, ordinary-only peer.
type refreshPeer struct {
	t *testing.T
	*upload.Client
	script           []int
	denyKey          bool
	entered, release chan struct{}

	mu      sync.Mutex
	key     ed25519.PrivateKey
	calls   []string
	current string
	mints   int
}

func newRefreshPeer(t *testing.T, script ...int) *refreshPeer {
	t.Helper()
	p := &refreshPeer{t: t, script: script, key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	p.Client = upload.New(server.URL)
	return p
}

func (p *refreshPeer) source(initial bool, log io.Writer) *mcpTokenSource {
	key := &upload.IssuedKey{PrivateKey: p.key, ExpiresAt: mintEpoch.Add(2 * time.Hour)}
	binding := upload.NewMCPTokenBinding(refreshStage, refreshAttempt, refreshBase)
	s := newAttemptMCPTokenSource(p.Client, refreshRun, key, binding, log)
	s.now = func() time.Time { return mintEpoch }
	if !initial {
		s.token = "previous"
	}
	return s
}

func (p *refreshPeer) check(want ...string) string {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Equal(p.calls, want) {
		p.t.Errorf("requests %v, want %v (runner/README.md, Run-bound MCP token refresh)", p.calls, want)
	}
	return p.current
}

func (p *refreshPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Error("request body unreadable")
		return
	}
	const run = "/v0/runs/" + refreshRun
	const stage = run + "/stages/" + refreshStage
	auth := r.Header.Get("Authorization")
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == run+"/mcp-token" || r.URL.Path == run+"/signing-key" {
		if r.Method != http.MethodPost || auth != "" || r.Header.Get("Cookie") != "" {
			p.t.Error("expected bootstrap POST without ambient credentials")
		}
		if r.URL.Path == run+"/mcp-token" {
			p.serveMint(w, r, body)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.calls = append(p.calls, "key")
		if p.denyKey {
			http.Error(w, refreshCanary, http.StatusForbidden)
			return
		}
		p.key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"private_key": p.key, "public_key": p.key.Public(), "run_id": refreshRun, "expires_at": mintEpoch.Add(2 * time.Hour)})
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == "" || auth != "Bearer "+p.current {
		p.t.Error("consumer sent missing or stale bearer")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST " + stage + "/progress":
		var v struct {
			Last string `json:"last_event"`
		}
		if json.Unmarshal(body, &v) != nil {
			p.t.Error("invalid progress body")
		}
		p.calls = append(p.calls, v.Last)
		w.WriteHeader(http.StatusNoContent)
	case "POST " + run + "/scope-amendments":
		p.calls = append(p.calls, "request")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"amend-1","status":"pending"}`)
	case "GET " + run + "/scope-amendments":
		p.calls = append(p.calls, "poll")
		_, _ = io.WriteString(w, `{"items":[{"id":"amend-1","stage_id":"`+refreshStage+`","status":"pending"}]}`)
	case "POST " + stage + "/reap-failure":
		var failure struct {
			Attempt string `json:"expected_attempt"`
		}
		if json.Unmarshal(body, &failure) != nil || failure.Attempt != refreshAttempt {
			p.t.Error("wrong failure attempt")
		}
		p.calls = append(p.calls, "failure")
		w.WriteHeader(http.StatusOK)
	case "POST " + run + "/plan-defects":
		p.calls = append(p.calls, "report")
		http.Error(w, "insufficient_scope", http.StatusForbidden)
	default:
		p.t.Error("unexpected consumer request")
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *refreshPeer) serveMint(w http.ResponseWriter, r *http.Request, body []byte) {
	kind := "empty"
	if len(body) > 0 {
		kind = "bound"
		want := `{"stage_id":"` + refreshStage + `","stage_attempt":"` + refreshAttempt + `","base_sha":"` + refreshBase + `"}`
		if string(body) != want {
			p.t.Error("mint changed pinned attempt or prepared base")
		}
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
	hash := sha256.Sum256(body)
	p.mu.Lock()
	public := p.key.Public().(ed25519.PublicKey)
	p.calls = append(p.calls, kind)
	n := p.mints
	p.mints++
	p.mu.Unlock()
	if err != nil || !ed25519.Verify(public, hash[:], sig) || r.ContentLength != int64(len(body)) {
		p.t.Error("wrong signing key, signature or length")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if n == 0 && p.entered != nil {
		close(p.entered)
		select {
		case <-p.release:
		case <-r.Context().Done():
			return
		}
	}
	status := 201
	if n < len(p.script) {
		status = p.script[n]
	}
	switch status {
	case refreshSlow:
		select {
		case <-r.Context().Done():
		case <-time.After(scaledD(20 * time.Second)):
			p.t.Error("optional mint lacked deadline")
		}
	case refreshDrop:
		panic(http.ErrAbortHandler)
	case refreshMalformed:
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, refreshCanary)
	case 201:
		token := fmt.Sprintf("fhm_synthetic_%d", n)
		p.mu.Lock()
		p.current = token
		p.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(upload.FetchMCPTokenResult{Token: token, TokenID: refreshCanary, ExpiresAt: mintEpoch.Add(time.Hour), RunID: refreshRun})
	default:
		http.Error(w, refreshCanary, status)
	}
}

// Supply stale fallbacks to the real consumers. Every request must use the
// new ordinary bearer, including the amendment receipt and failure report.
func (p *refreshPeer) consumers(s *mcpTokenSource) {
	t := p.t
	t.Helper()
	ctx := t.Context()
	cfg := config{runID: refreshRun, stageID: refreshStage, mcpTokens: s}
	var diag bytes.Buffer
	tee := newProgressTee(io.Discard, p.Client, refreshRun, refreshStage, "previous", &diag)
	tee.tokens = s
	tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
	_, _ = io.WriteString(tee, `{"event":"stage_progress","last_event_kind":"heartbeat"}`)
	tee.wg.Wait()
	if diag.Len() != 0 {
		t.Error("ordinary progress rejected")
	}
	row, err := p.RequestScopeAmendment(ctx, upload.RequestScopeAmendmentArgs{
		RunID: refreshRun, MCPToken: cfg.freshMCPToken(ctx, "previous"),
		Paths: []upload.ScopeAmendmentPath{{Path: "test.go", Operation: "modify"}}, Reason: "test",
	})
	if err != nil || row.ID != "amend-1" || row.Status != "pending" {
		t.Fatal("missing pending amendment receipt")
	}
	rows, _ := detectUndecidedScopeAmendments(ctx, p.Client, cfg, "previous", "implement", io.Discard)
	if len(rows) != 1 || rows[0].ID != row.ID {
		t.Error("amendment poll missed pending receipt")
	}
	reportTerminalRunnerFailure(ctx, cfg, p.Client, "previous", refreshAttempt, &diag, "trace_upload", "failed", 1)
	if !strings.Contains(diag.String(), "runner_failure_reported") {
		t.Error("failure report rejected")
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.BaseURL+"/v0/runs/"+refreshRun+"/plan-defects", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.bearer(ctx))
	resp, err := p.HTTP.Do(req)
	if err != nil {
		t.Fatal("report probe failed")
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 403 || strings.TrimSpace(string(msg)) != "insufficient_scope" {
		t.Error("expected reporting refusal for ordinary grant")
	}
}

func TestMCPTokenSource_BoundFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		next   string
	}{
		{"malformed-400", 400, "empty"}, {"stale-409", 409, "empty"},
		{"unavailable-503", 503, "bound"}, {"signature", 401, "bound"},
		{"older-endpoint", 404, "bound"}, {"server-error", 500, "bound"},
		{"transport", refreshDrop, "bound"}, {"malformed-201", refreshMalformed, "bound"},
	} {
		for _, mode := range []string{"initial", "refresh"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				p := newRefreshPeer(t, tc.status, 201)
				var log bytes.Buffer
				s := p.source(mode == "initial", &log)
				if mode == "initial" {
					if _, err := s.mint(t.Context()); err != nil {
						t.Fatal("initial fallback failed")
					}
				}
				got := s.bearer(t.Context())
				token := p.check("bound", "empty")
				if token == "" || got != token || !s.tokenExpiry.Equal(mintEpoch.Add(time.Hour)) || !s.nextAttempt.IsZero() {
					t.Fatal("ordinary bearer or refresh schedule lost")
				}
				p.consumers(s)
				if strings.Contains(log.String(), refreshCanary) || strings.Contains(log.String(), token) || !strings.Contains(log.String(), "mcp_token_binding_fallback") {
					t.Error("unsafe or missing fallback diagnostic")
				}
				s.now = func() time.Time { return mintEpoch.Add(time.Hour - mcpTokenRefreshSkew) }
				next := s.bearer(t.Context())
				current := p.check("bound", "empty", "gate", "heartbeat", "request", "poll", "failure", "report", tc.next)
				if next == token || next != current {
					t.Error("scheduled refresh failed")
				}
			})
		}
	}
	for _, tc := range []struct {
		name   string
		status int
		next   string
	}{
		{"retire-then-ordinary-fails", 409, "empty"},
		{"retire-400-then-ordinary-fails", 400, "empty"},
		{"transient-then-ordinary-fails", 503, "bound"},
		{"both-denied", 403, "bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRefreshPeer(t, tc.status, 403)
			var log bytes.Buffer
			s := p.source(false, &log)
			if s.bearer(t.Context()) != "previous" || !s.nextAttempt.Equal(mintEpoch.Add(30*time.Second)) {
				t.Fatal("double failure lost previous bearer or backoff")
			}
			s.now = func() time.Time { return mintEpoch.Add(29 * time.Second) }
			if s.bearer(t.Context()) != "previous" || strings.Contains(log.String(), refreshCanary) {
				t.Error("unsafe diagnostic or premature retry")
			}
			p.check("bound", "empty")
			s.now = func() time.Time { return mintEpoch.Add(30 * time.Second) }
			got := s.bearer(t.Context())
			if got != p.check("bound", "empty", tc.next) || !s.nextAttempt.IsZero() {
				t.Error("failed to recover on schedule")
			}
		})
	}
	t.Run("diagnostics", func(t *testing.T) {
		s, fc, log := newTestTokenSource("previous", mintEpoch, mintEpoch.Add(time.Hour), time.Hour)
		s.binding = upload.NewMCPTokenBinding(refreshStage, refreshAttempt, refreshBase)
		fc.fetchErr = errors.New(refreshCanary)
		if s.bearer(t.Context()) != "previous" || fc.count("fetch_mcp_token") != 2 || strings.Contains(log.String(), refreshCanary) {
			t.Error("unsafe fallback diagnostic or unexpected mint count")
		}
	})
	t.Run("initial-both-denied", func(t *testing.T) {
		p := newRefreshPeer(t, 409, 403)
		s := p.source(true, nil)
		got, err := s.mint(t.Context())
		if err == nil || got != nil || strings.Contains(err.Error(), refreshCanary) || s.bearer(t.Context()) != "" || s.binding != nil {
			t.Error("initial double failure must retire binding and leave no bearer")
		}
		p.check("bound", "empty")
	})
	t.Run("legacy-201", func(t *testing.T) {
		p := newRefreshPeer(t, 201)
		s := p.source(true, nil)
		if _, err := s.mint(t.Context()); err != nil {
			t.Fatal("legacy mint failed")
		}
		p.consumers(s)
		p.check("bound", "gate", "heartbeat", "request", "poll", "failure", "report")
	})
	t.Run("missing-coordinates", func(t *testing.T) {
		p := newRefreshPeer(t, 201, 503)
		key := &upload.IssuedKey{PrivateKey: p.key, ExpiresAt: mintEpoch.Add(2 * time.Hour)}
		missing := upload.NewMCPTokenBinding(refreshStage, "", refreshBase)
		s := newAttemptMCPTokenSource(p.Client, refreshRun, key, missing, nil)
		got, err := s.mint(t.Context())
		if err != nil || got.Token != p.check("empty") {
			t.Fatal("missing coordinate did not select ordinary issuance")
		}
		s.now = func() time.Time { return mintEpoch.Add(time.Hour) }
		if s.bearer(t.Context()) != got.Token || s.nextAttempt.IsZero() {
			t.Error("ordinary failure lost bearer or backoff")
		}
		p.check("empty", "empty")
	})
	t.Run("key-denied", func(t *testing.T) {
		p := newRefreshPeer(t)
		p.mu.Lock()
		p.denyKey = true
		p.mu.Unlock()
		var log bytes.Buffer
		s := p.source(false, &log)
		s.keyExpiry = mintEpoch
		for range 2 {
			if s.bearer(t.Context()) != "previous" {
				t.Fatal("key failure changed bearer")
			}
		}
		p.check("key")
		if strings.Contains(log.String(), refreshCanary) || !strings.Contains(log.String(), `"step":"issue_key"`) || !s.nextAttempt.Equal(mintEpoch.Add(30*time.Second)) {
			t.Error("unsafe key diagnostic or missing backoff")
		}
	})
}

func TestMCPTokenSource_RefreshKeepsAttempt(t *testing.T) {
	p := newRefreshPeer(t)
	key := &upload.IssuedKey{PrivateKey: slices.Clone(p.key), ExpiresAt: mintEpoch.Add(time.Hour)}
	binding := upload.NewMCPTokenBinding(refreshStage, refreshAttempt, refreshBase)
	s := newAttemptMCPTokenSource(p.Client, refreshRun, key, binding, nil)
	// Overwrite caller-owned inputs. Both signatures must still name the
	// prepared tip, including after a different signing key is issued.
	clear(key.PrivateKey)
	key.ExpiresAt = time.Time{}
	*binding = *upload.NewMCPTokenBinding(refreshStage, "dispatch/2", strings.Repeat("c", 40))
	first, err := s.mint(t.Context())
	if err != nil || first.Token != p.check("bound") {
		t.Fatal("initial mint lost private key or binding")
	}
	s.now = func() time.Time { return mintEpoch }
	if s.bearer(t.Context()) != first.Token {
		t.Error("initial token not cached")
	}
	s.tokenExpiry = mintEpoch
	beforeRotation := s.bearer(t.Context())
	if beforeRotation != p.check("bound", "bound") || beforeRotation == first.Token {
		t.Error("caller mutation changed key or expiry before rotation")
	}
	s.now = func() time.Time { return mintEpoch.Add(55 * time.Minute) }
	got := s.bearer(t.Context())
	if got != p.check("bound", "bound", "key", "bound") || got == beforeRotation {
		t.Error("key rotation changed binding or failed to refresh")
	}
}

type renewalResult struct {
	*fakeMintClient
	key *upload.IssuedKey
	err error
}

func (c renewalResult) IssueKey(context.Context, string, time.Duration) (*upload.IssuedKey, error) {
	return c.key, c.err
}

func TestMCPTokenSource_MissingKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  *upload.IssuedKey
		err  error
	}{
		{"nil-renewal", nil, nil},
		{"partial-renewal", &upload.IssuedKey{PrivateKey: make([]byte, ed25519.PrivateKeySize)}, errors.New(refreshCanary)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fc, log := newTestTokenSource("previous", mintEpoch, mintEpoch, time.Hour)
			s.client = renewalResult{fc, tc.key, tc.err}
			if s.bearer(t.Context()) != "previous" || fc.count("fetch_mcp_token") != 0 || !s.nextAttempt.Equal(mintEpoch.Add(30*time.Second)) || strings.Contains(log.String(), refreshCanary) {
				t.Error("failed renewal allowed mint, lost backoff or leaked detail")
			}
		})
	}

	p := newRefreshPeer(t)
	s := newAttemptMCPTokenSource(p.Client, refreshRun, nil, upload.NewMCPTokenBinding(refreshStage, refreshAttempt, refreshBase), nil)
	s.now = func() time.Time { return mintEpoch }
	if _, err := s.mint(t.Context()); err == nil || s.bearer(t.Context()) != "" {
		t.Error("initial mint without key issued a bearer")
	}
	p.check()
	s.token = "previous"
	// Keep expiry fresh so it cannot mask the absent key check.
	s.keyExpiry = mintEpoch.Add(time.Hour)
	if got := s.bearer(t.Context()); got != p.check("key", "bound") {
		t.Error("missing key not renewed before mint")
	}
}

// Observe attempts above HTTP too. A cancelled parent or invalid key can
// prevent egress even when the source erroneously calls the uploader.
type refreshProbe struct {
	*upload.Client
	cancel    context.CancelFunc
	deadlines []time.Time
}

func (p *refreshProbe) FetchMCPToken(ctx context.Context, args upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error) {
	deadline, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, deadline)
	token, err := p.Client.FetchMCPToken(ctx, args)
	if p.cancel != nil {
		p.cancel()
	}
	return token, err
}

func TestMCPTokenSource_FallbackBudget(t *testing.T) {
	for _, mode := range []string{"initial", "refresh"} {
		t.Run(mode, func(t *testing.T) {
			p := newRefreshPeer(t, refreshSlow, 201)
			s := p.source(mode == "initial", nil)
			probe := &refreshProbe{Client: p.Client}
			s.client = probe
			ctx, cancel := context.WithTimeout(t.Context(), scaledD(2*time.Second))
			defer cancel()
			if mode == "initial" {
				if _, err := s.mint(ctx); err != nil {
					t.Fatal("slow optional request exhausted initial budget")
				}
			} else {
				cancel() // Even a cancelled caller cannot poison the shared refresh.
			}
			got := s.bearer(ctx)
			if got == "" || got != p.check("bound", "empty") || len(probe.deadlines) != 2 || !probe.deadlines[0].Before(probe.deadlines[1]) {
				t.Fatal("slow mint did not leave time for one signed ordinary request")
			}
			p.consumers(s)
			s.now = func() time.Time { return mintEpoch.Add(55 * time.Minute) }
			if s.bearer(t.Context()) == got {
				t.Error("timed out binding was not retried")
			}
			p.check("bound", "empty", "gate", "heartbeat", "request", "poll", "failure", "report", "bound")
		})
	}
	t.Run("bounded-initial", func(t *testing.T) {
		p := newRefreshPeer(t, 503, 201)
		s := p.source(true, nil)
		probe := &refreshProbe{Client: p.Client}
		s.client = probe
		ctx, cancel := context.WithTimeout(t.Context(), scaledD(30*time.Second))
		defer cancel()
		start := time.Now()
		_, err := s.mint(ctx)
		end := time.Now()
		if err != nil || len(probe.deadlines) != 2 {
			t.Fatal("missing initial fallback")
		}
		if d := probe.deadlines[1]; d.Before(start.Add(15*time.Second)) || d.After(end.Add(15*time.Second)) {
			t.Error("initial fallback lacks shared 15s deadline")
		}
		p.check("bound", "empty")
	})
	t.Run("cancelled", func(t *testing.T) {
		p := newRefreshPeer(t, 409, 201)
		s := p.source(true, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		probe := &refreshProbe{Client: p.Client, cancel: cancel}
		s.client = probe
		_, err := s.mint(ctx)
		if refused, ok := errors.AsType[*upload.MCPTokenBindingError](err); !ok || refused.StatusCode != 409 || len(probe.deadlines) != 1 || s.binding != nil {
			t.Error("cancelled parent lost refusal or attempted fallback")
		}
		p.check("bound")
	})
	t.Run("invalid-key", func(t *testing.T) {
		p := newRefreshPeer(t, 503, 201)
		s := p.source(true, nil)
		s.privateKey = s.privateKey[:ed25519.PrivateKeySize-1]
		probe := &refreshProbe{Client: p.Client}
		s.client = probe
		if _, err := s.mint(t.Context()); err == nil || len(probe.deadlines) != 0 {
			t.Error("attempted mint without a usable key")
		}
		p.check()
	})
}

func TestMCPTokenSource_BoundConcurrentConsumers(t *testing.T) {
	p := newRefreshPeer(t, 503, 201)
	p.mu.Lock()
	p.entered, p.release = make(chan struct{}), make(chan struct{})
	p.mu.Unlock()
	s := p.source(false, nil)
	cfg := config{runID: refreshRun, stageID: refreshStage, mcpTokens: s}
	ctx, cancel := context.WithTimeout(t.Context(), scaledD(15*time.Second))
	defer cancel()
	done := make(chan int, 1)
	go func() {
		rows, _ := detectUndecidedScopeAmendments(ctx, p.Client, cfg, "previous", "implement", io.Discard)
		done <- len(rows)
	}()
	select {
	case <-p.entered:
	case <-ctx.Done():
		close(p.release)
		<-done
		t.Fatal("amendment consumer did not enter mint")
	}
	tee := newProgressTee(io.Discard, p.Client, refreshRun, refreshStage, "previous", io.Discard)
	tee.tokens = s
	_, _ = io.WriteString(tee, `{"event":"stage_progress","last_event_kind":"heartbeat"}`)
	if s.mu.TryLock() {
		s.mu.Unlock()
		t.Error("source unlocked during bound mint")
	}
	close(p.release)
	tee.wg.Wait()
	if <-done != 1 {
		t.Error("concurrent amendment read failed")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) != 4 || !slices.Equal(p.calls[:2], []string{"bound", "empty"}) || !slices.Contains(p.calls, "heartbeat") || !slices.Contains(p.calls, "poll") {
		t.Errorf("expected one mint pair shared by both consumers, got %v", p.calls)
	}
}

func (p *refreshProbe) IssueKey(ctx context.Context, runID string, ttl time.Duration) (*upload.IssuedKey, error) {
	deadline, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, deadline)
	return p.Client.IssueKey(ctx, runID, ttl)
}

func TestMCPTokenSource_RenewalBudget(t *testing.T) {
	for _, mode := range []string{"bound", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			p := newRefreshPeer(t, 201)
			s := p.source(false, nil)
			s.keyExpiry = mintEpoch
			calls := []string{"key", "empty"}
			if mode == "bound" {
				p.script = []int{503, 201}
				calls = []string{"key", "bound", "empty"}
			} else {
				s.binding = nil
			}
			probe := &refreshProbe{Client: p.Client}
			s.client = probe
			start := time.Now()
			got := s.bearer(t.Context())
			end := time.Now()
			if got != p.check(calls...) || len(probe.deadlines) != len(calls) {
				t.Fatal("wrong issuance sequence following key renewal")
			}
			d := probe.deadlines[0]
			if d.Before(start.Add(15*time.Second)) || d.After(end.Add(15*time.Second)) || !probe.deadlines[len(calls)-1].Equal(d) {
				t.Error("key renewal and ordinary mint must share one 15s deadline")
			}
		})
	}
}
