package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
		t.Fatal("deliberately empty source returned a bearer")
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
	fc.fetchErr = errors.New("401 authentication_required " + mintCanary)
	if got := s.bearer(context.Background()); got != "fhm_old" {
		t.Fatalf("bearer = %q, want stale fhm_old", got)
	}
	if !strings.Contains(log.String(), `"event":"mcp_token_refresh_degraded"`) || !strings.Contains(log.String(), `"step":"fetch_mcp_token"`) {
		t.Fatalf("log missing fetch degrade: %q", log.String())
	}
	if strings.Contains(log.String(), mintCanary) {
		t.Error("raw token error leaked on refresh")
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

// mintPeer verifies the real signed transport. Record only event names.
// Every successful mint invalidates the previous value at this peer.
const (
	mintRun         = "11111111-2222-3333-4444-555555555555"
	mintStage       = "22222222-3333-4444-5555-666666666666"
	mintAttempt     = "opaque-dispatch/1"
	mintCanary      = "private-peer-detail"
	dropConnection  = -1
	waitForDeadline = -2
	invalidCreated  = -3
)

type mintPeer struct {
	t *testing.T
	*upload.Client
	key        *upload.IssuedKey
	head       string
	prompt     *upload.FetchedPrompt
	script     []int
	shortFirst bool
	denyKey    bool
	mu         sync.Mutex
	events     []string
	mints      int
	current    string
	ordinary   bool
}

func newMintPeer(t *testing.T, head string, script ...int) *mintPeer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &mintPeer{t: t, head: head, script: script, prompt: standaloneImplementPromptResp(),
		key: &upload.IssuedKey{RunID: mintRun, PrivateKey: priv, PublicKey: pub, ExpiresAt: time.Now().Add(time.Hour)}}
	p.prompt.StageAttempt = mintAttempt
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	p.Client = upload.New(srv.URL)
	return p
}

func (p *mintPeer) mark(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
}

func (p *mintPeer) snapshot() ([]string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events), p.current
}

func (p *mintPeer) checkMints(want ...string) {
	p.t.Helper()
	events, _ := p.snapshot()
	got := slices.DeleteFunc(events, func(e string) bool { return e != "bound" && e != "empty" })
	if !slices.Equal(got, want) {
		p.t.Errorf("mint sequence %v, want %v (runner/README.md, Run-bound MCP token refresh)", got, want)
	}
}

func (p *mintPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Error("request read failed")
		return
	}
	path := r.URL.Path
	const runPath = "/v0/runs/" + mintRun
	stagePath := "/v0/stages/" + p.prompt.StageID
	auth := r.Header.Get("Authorization")
	signed := func(message []byte) {
		digest := sha256.Sum256(message)
		sig, err := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
		if err != nil || !ed25519.Verify(p.key.PublicKey, digest[:], sig) || auth != "" || r.Header.Get("Cookie") != "" {
			p.t.Error("expected signature over exact bytes without session or bearer")
		}
	}
	w.Header().Set("Content-Type", "application/json")
	switch path {
	case runPath + "/signing-key":
		p.mark("key")
		if auth != "" || r.Header.Get("Cookie") != "" {
			p.t.Error("unexpected bootstrap identity")
		}
		if p.denyKey {
			http.Error(w, mintCanary, http.StatusForbidden)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"run_id": mintRun, "private_key": p.key.PrivateKey, "public_key": p.key.PublicKey, "expires_at": p.key.ExpiresAt})
	case stagePath + "/prompt":
		signed([]byte("prompt:" + p.prompt.StageID))
		p.mark("prompt")
		_ = json.NewEncoder(w).Encode(p.prompt)
	case stagePath + "/retry":
		signed(nil)
		if len(body) != 0 || r.Method != "POST" {
			p.t.Error("retry transport changed")
		}
		p.mark("retry")
		w.WriteHeader(http.StatusUnprocessableEntity)
	case runPath + "/mcp-token":
		signed(body)
		if r.Method != "POST" || r.ContentLength != int64(len(body)) {
			p.t.Error("wrong mint method or length")
		}
		p.serveMint(w, r, body)
	case runPath + "/scope-amendments", runPath + "/stages/" + mintStage + "/progress", runPath + "/stages/" + mintStage + "/reap-failure", runPath + "/plan-defects":
		p.mu.Lock()
		allowed := p.current != "" && auth == "Bearer "+p.current
		ordinary := p.ordinary
		p.mu.Unlock()
		if !allowed {
			p.t.Error("consumer used stale or missing bearer")
			w.WriteHeader(401)
			return
		}
		switch {
		case strings.HasSuffix(path, "/progress"):
			var v struct {
				Last string `json:"last_event"`
			}
			if json.Unmarshal(body, &v) != nil || r.Method != "POST" {
				p.t.Error("bad progress wire")
			}
			p.mark(v.Last)
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/scope-amendments"):
			if r.Method != "GET" {
				p.t.Error("expected amendment poll")
			}
			p.mark("poll")
			_, _ = io.WriteString(w, `{"items":[]}`)
		case strings.HasSuffix(path, "/reap-failure"):
			var failure struct {
				Attempt string `json:"expected_attempt"`
			}
			if json.Unmarshal(body, &failure) != nil || failure.Attempt != p.prompt.StageAttempt || r.Method != "POST" {
				p.t.Error("lost failure attempt")
			}
			p.mark("failure")
		default:
			if ordinary {
				http.Error(w, "insufficient_scope", http.StatusForbidden)
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (p *mintPeer) serveMint(w http.ResponseWriter, r *http.Request, body []byte) {
	kind := "empty"
	if len(body) > 0 {
		kind = "bound"
		want, _ := json.Marshal(struct {
			ID      string `json:"stage_id"`
			Attempt string `json:"stage_attempt"`
			Head    string `json:"base_sha"`
		}{p.prompt.StageID, p.prompt.StageAttempt, p.head})
		if !bytes.Equal(body, want) {
			p.t.Error("signed coordinates differ from prepared HEAD and prompt attempt")
		}
	}
	p.mu.Lock()
	p.events = append(p.events, kind)
	n := p.mints
	p.mints++
	p.mu.Unlock()
	status := 201
	if n < len(p.script) {
		status = p.script[n]
	}
	switch status {
	case waitForDeadline:
		select {
		case <-r.Context().Done():
		case <-time.After(scaledD(20 * time.Second)):
			p.t.Error("mint had no bounded deadline")
		}
	case dropConnection:
		panic(http.ErrAbortHandler)
	case invalidCreated:
		w.WriteHeader(201)
		_, _ = io.WriteString(w, mintCanary)
	case 201:
		expiry := time.Now().Add(time.Hour)
		if p.shortFirst && n == 0 {
			expiry = time.Now().Add(time.Minute)
		}
		var secret [32]byte
		_, _ = rand.Read(secret[:])
		token := "fhm_" + base64.RawURLEncoding.EncodeToString(secret[:])
		p.mu.Lock()
		p.current, p.ordinary = token, kind == "empty"
		p.mu.Unlock()
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(upload.FetchMCPTokenResult{Token: token, TokenID: mintCanary, ExpiresAt: expiry, RunID: mintRun})
	default:
		http.Error(w, mintCanary, status)
	}
}

var mintFailures = []struct {
	name      string
	status    int
	permanent bool
}{
	{"malformed-400", 400, true}, {"stale-409", 409, true}, {"unavailable-503", 503, false},
	{"signature", 401, false}, {"older-endpoint", 404, false}, {"server-error", 500, false},
	{"timeout", waitForDeadline, false}, {"transport", dropConnection, false}, {"malformed-201", invalidCreated, false},
}

func (p *mintPeer) expiredSource(log io.Writer) *mcpTokenSource {
	s := newMCPTokenSource(p.Client, mintRun, "expired", time.Now().Add(-time.Minute), p.key, log)
	s.binding = upload.NewMCPTokenBinding(mintStage, p.prompt.StageAttempt, p.head)
	return s
}

// Exercise the actual consumers with the previous bearer as their fallback.
// The peer checks the new ordinary value on every request.
func (p *mintPeer) checkConsumers(s *mcpTokenSource, original string, tee *progressTee) {
	t := p.t
	t.Helper()
	ctx := t.Context()
	cfg := config{runID: mintRun, stageID: mintStage, mcpTokens: s}
	tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
	_, _ = io.WriteString(tee, `{"event":"stage_progress","last_event_kind":"heartbeat"}`)
	tee.wg.Wait()
	detectUndecidedScopeAmendments(ctx, p.Client, cfg, original, "implement", io.Discard)
	reportTerminalRunnerFailure(ctx, cfg, p.Client, original, p.prompt.StageAttempt, io.Discard, "trace_upload", "failed", 1)
	if err := p.RetryStage(ctx, upload.RetryStageArgs{StageID: mintStage, PrivateKey: p.key.PrivateKey}); !errors.Is(err, upload.ErrRetryNotApplicable) {
		t.Error("expected signed retry lifecycle refusal")
	}
	events, token := p.snapshot()
	for _, want := range []string{"gate", "heartbeat", "poll", "failure", "retry"} {
		if !slices.Contains(events, want) {
			t.Errorf("missing consumer %s in %v", want, events)
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.BaseURL+"/v0/runs/"+mintRun+"/plan-defects", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		t.Fatal("report probe failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 403 || strings.TrimSpace(string(raw)) != "insufficient_scope" {
		t.Error("ordinary token acquired reporting")
	}
}

func TestMCPTokenSource_BoundFallback(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range mintFailures {
		t.Run(tc.name, func(t *testing.T) {
			p := newMintPeer(t, head, tc.status, 201)
			var log bytes.Buffer
			s := p.expiredSource(&log)
			got := s.bearer(t.Context())
			p.checkMints("bound", "empty")
			_, token := p.snapshot()
			if token == "" || got != token || !s.tokenExpiry.After(time.Now()) || !s.nextAttempt.IsZero() {
				t.Fatal("refresh failed to deliver renewed ordinary bearer")
			}
			tee := newProgressTee(io.Discard, p.Client, mintRun, mintStage, "expired", io.Discard)
			tee.tokens = s
			p.checkConsumers(s, "expired", tee)
			if strings.Contains(log.String(), mintCanary) || strings.Contains(log.String(), token) || !strings.Contains(log.String(), "mcp_token_binding_fallback") {
				t.Error("unsafe or missing refresh diagnostic")
			}
			s.tokenExpiry = time.Time{}
			if s.bearer(t.Context()) == token {
				t.Error("next refresh did not renew bearer")
			}
			next := "bound"
			if tc.permanent {
				next = "empty"
			}
			p.checkMints("bound", "empty", next)
		})
	}
	for _, tc := range []struct {
		name   string
		status int
		next   string
	}{
		{"both-denied", 403, "bound"}, {"retired-despite-failure", 409, "empty"}, {"transient-failure", 503, "bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newMintPeer(t, head, tc.status, 403)
			var log bytes.Buffer
			s := p.expiredSource(&log)
			for range 2 {
				if s.bearer(t.Context()) != "expired" {
					t.Fatal("failed pair lost old bearer")
				}
			}
			p.checkMints("bound", "empty")
			if !s.nextAttempt.After(time.Now()) || strings.Contains(log.String(), mintCanary) {
				t.Error("missing backoff or unsafe diagnostics")
			}
			s.now = func() time.Time { return s.nextAttempt }
			if s.bearer(t.Context()) == "expired" {
				t.Error("did not recover after backoff")
			}
			p.checkMints("bound", "empty", tc.next)
		})
	}
	t.Run("legacy-only", func(t *testing.T) {
		p := newMintPeer(t, head, 500)
		s := p.expiredSource(io.Discard)
		s.binding = nil
		if s.bearer(t.Context()) != "expired" {
			t.Error("failed legacy request changed bearer")
		}
		p.checkMints("empty")
	})
	t.Run("key-denied", func(t *testing.T) {
		p := newMintPeer(t, head)
		p.denyKey = true
		var log bytes.Buffer
		s := p.expiredSource(&log)
		s.key.ExpiresAt = time.Time{}
		if s.bearer(t.Context()) != "expired" || strings.Contains(log.String(), mintCanary) {
			t.Error("key refusal leaked detail or changed bearer")
		}
		if events, _ := p.snapshot(); !slices.Equal(events, []string{"key"}) {
			t.Errorf("key denial calls %v", events)
		}
	})
}

func TestMCPTokenSource_RefreshKeepsAttempt(t *testing.T) {
	repo, git := compileGateRepo(t)
	git("commit", "--allow-empty", "-m", "start")
	p := newMintPeer(t, gitHead(t, repo))
	s := p.expiredSource(io.Discard)
	start := s.bearer(t.Context())
	git("commit", "--allow-empty", "-m", "later")
	if gitHead(t, repo) == p.head {
		t.Fatal("checkout did not move")
	}
	s.tokenExpiry = time.Time{}
	s.key.ExpiresAt = time.Time{}
	if p.key.ExpiresAt.IsZero() || &s.key.PrivateKey[0] == &p.key.PrivateKey[0] {
		t.Fatal("refresh shares the original signing key")
	}
	if s.bearer(t.Context()) == start {
		t.Fatal("refresh kept expired bearer")
	}
	if events, _ := p.snapshot(); !slices.Equal(events, []string{"bound", "key", "bound"}) {
		t.Errorf("refresh changed coordinates or skipped renewal %v", events)
	}
}

type pausedMint struct {
	*upload.Client
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *pausedMint) FetchMCPToken(ctx context.Context, a upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error) {
	c.once.Do(func() {
		close(c.entered)
		select {
		case <-c.release:
		case <-ctx.Done():
		}
	})
	return c.Client.FetchMCPToken(ctx, a)
}

func TestMCPTokenSource_BoundConcurrentConsumers(t *testing.T) {
	p := newMintPeer(t, strings.Repeat("a", 40), 503, 201)
	var log bytes.Buffer
	sink := newSyncWriter(&log)
	s := p.expiredSource(sink)
	pause := &pausedMint{Client: p.Client, entered: make(chan struct{}), release: make(chan struct{})}
	s.client = pause
	orig := scopeAmendmentWatchInterval
	scopeAmendmentWatchInterval = 10 * time.Millisecond
	t.Cleanup(func() { scopeAmendmentWatchInterval = orig })
	ctx, cancel := context.WithTimeout(t.Context(), scaledD(10*time.Second))
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchScopeAmendments(ctx, p.Client, config{runID: mintRun, stageID: mintStage, mcpTokens: s}, "expired", "implement", sink)
	}()
	select {
	case <-pause.entered:
	case <-ctx.Done():
		close(pause.release)
		<-done
		t.Fatal("watcher never entered refresh")
	}
	tee := newProgressTee(sink, p.Client, mintRun, mintStage, "expired", sink)
	tee.tokens = s
	_, _ = io.WriteString(tee, `{"event":"stage_progress","last_event_kind":"heartbeat"}`)
	if s.mu.TryLock() {
		s.mu.Unlock()
		t.Error("source unlocked during mint")
	}
	close(pause.release)
	tee.wg.Wait()
	for ctx.Err() == nil {
		if events, _ := p.snapshot(); slices.Contains(events, "poll") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	events, _ := p.snapshot()
	if !slices.Contains(events, "poll") || !slices.Contains(events, "heartbeat") || !strings.Contains(log.String(), "mcp_token_refreshed") {
		t.Errorf("missing simultaneous consumer %v", events)
	}
	p.checkMints("bound", "empty")
}

// Count attempts above HTTP so a cancelled context or a bad key cannot
// conceal an erroneous fallback that the transport itself would reject.
func TestMCPTokenSource_FallbackBudget(t *testing.T) {
	for _, mode := range []string{"cancelled", "invalid-key"} {
		t.Run(mode, func(t *testing.T) {
			s, fc, _ := newTestTokenSource("old", mintEpoch, mintEpoch.Add(time.Hour), time.Hour)
			s.binding = upload.NewMCPTokenBinding(mintStage, mintAttempt, strings.Repeat("e", 40))
			fc.fetchErr = errors.New("mint failed")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			} else {
				s.key.PrivateKey = nil
			}
			if _, err := s.mint(ctx); err == nil || fc.count("fetch_mcp_token") != 1 {
				t.Error("attempted fallback without usable key or parent budget")
			}
		})
	}
}

func TestMCPTokenSource_MissingKey(t *testing.T) {
	p := newMintPeer(t, strings.Repeat("c", 40))
	s := newMCPTokenSource(p.Client, mintRun, "expired", time.Time{}, nil, io.Discard)
	s.binding = upload.NewMCPTokenBinding(mintStage, mintAttempt, p.head)
	got := s.bearer(t.Context())
	events, token := p.snapshot()
	if got == "" || got != token || !slices.Equal(events, []string{"key", "bound"}) {
		t.Errorf("missing key was not renewed before signed mint %v", events)
	}
}
