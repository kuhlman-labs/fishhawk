package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// mcpTokenRefreshSkew is how close to its expiry a stored credential (the
// fhm_ bearer OR the per-run signing key that mints it) may get before
// bearer() re-mints it. Five minutes comfortably exceeds any single
// post-agent call, so a token handed out by bearer() is still valid when the
// request it authorizes lands.
const mcpTokenRefreshSkew = 5 * time.Minute

// mcpTokenRefreshRetryInterval is the minimum gap between refresh attempts
// after a GENUINE mint failure. Without it every consumer poll during a
// backend outage would issue its own IssueKey + FetchMCPToken pair.
const mcpTokenRefreshRetryInterval = 30 * time.Second

// mcpTokenRefreshTimeout bounds one refresh (IssueKey + FetchMCPToken). The
// refresh runs under context.WithTimeout(context.WithoutCancel(ctx), …) — a
// context DETACHED from the caller's cancellation — so the mutex held across
// it is held for at most this long, and a caller cancelling its own context
// can never fail a refresh (nor stamp the retry backoff) on its behalf.
const mcpTokenRefreshTimeout = 15 * time.Second

// mcpTokenClient is the narrow capability mcpTokenSource needs from the
// upload client. upload.Client and the uploadClient test seam satisfy it.
type mcpTokenClient interface {
	IssueKey(ctx context.Context, runID string, ttl time.Duration) (*upload.IssuedKey, error)
	FetchMCPToken(ctx context.Context, args upload.FetchMCPTokenArgs) (*upload.FetchMCPTokenResult, error)
}

// mcpTokenSource owns the run-bound fhm_ bearer and lazily re-mints it when it
// nears expiry (#3255). The token is minted with a fixed 60-minute TTL but a
// stage's wall clock is unbounded by any fixed margin (each verify-fix
// re-invocation gets the full agent timeout again), so every post-agent
// consumer reads the bearer at its point of use through bearer().
//
// The source keeps its OWN copy of the per-run Ed25519 signing key and never
// writes back to run()'s issuedKey local: bearer() is called concurrently from
// the progress tee's report goroutine and the amendment watch goroutine, so a
// write-back would race the main goroutine's reads. The backend's signing-key
// Issue is multi-call-safe on migration 0012+ (see
// reissueSigningKeyForTerminalUpload), so an extra issuance is correct.
//
// A nil *mcpTokenSource is valid: bearer() returns "" with no network call.
type mcpTokenSource struct {
	client  mcpTokenClient
	runID   string
	logSink io.Writer
	now     func() time.Time

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time
	key         *upload.IssuedKey
	nextAttempt time.Time
	binding     *upload.MCPTokenBinding // immutable until retired by a permanent refusal
}

// newMCPTokenSource takes a private copy of the prompt signing key.
// run publishes the source only after seeding it with a successful mint.
func newMCPTokenSource(client mcpTokenClient, runID, token string, expiry time.Time, key *upload.IssuedKey, logSink io.Writer) *mcpTokenSource {
	if logSink == nil {
		logSink = io.Discard
	}
	if key != nil {
		owned := *key
		owned.PrivateKey = slices.Clone(key.PrivateKey)
		key = &owned
	}
	return &mcpTokenSource{
		client:      client,
		runID:       runID,
		logSink:     logSink,
		now:         time.Now,
		token:       token,
		tokenExpiry: expiry,
		key:         key,
	}
}

// mint runs before publication or under mu. Only the optional leg gets a
// shorter deadline. Reserve half the remaining budget for a separately
// signed ordinary request, even after a slow signing-key renewal.
func (s *mcpTokenSource) mint(ctx context.Context) (*upload.FetchMCPTokenResult, error) {
	args := upload.FetchMCPTokenArgs{RunID: s.runID, PrivateKey: s.key.PrivateKey, Binding: s.binding}
	if args.Binding == nil {
		return s.client.FetchMCPToken(ctx, args)
	}
	ctx, cancel := context.WithTimeout(ctx, mcpTokenRefreshTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	optional, stop := context.WithTimeout(ctx, time.Until(deadline)/2)
	tok, err := s.client.FetchMCPToken(optional, args)
	stop()
	if err == nil {
		return tok, nil
	}

	// Retirement survives even a failed fallback. A transient outage may
	// retry the original tuple only at the next scheduled refresh.
	var refused *upload.MCPTokenBindingError
	if errors.As(err, &refused) {
		s.binding = nil
	}
	if ctx.Err() != nil || len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, err
	}
	_, _ = fmt.Fprintln(s.logSink, `{"event":"mcp_token_binding_fallback"}`)
	args.Binding = nil
	return s.client.FetchMCPToken(ctx, args)
}

// bearer returns a bearer valid for at least mcpTokenRefreshSkew, re-minting
// the signing key and then the token when needed. It is BEST-EFFORT and never
// errors: every failure path returns the stored (possibly stale) token, so the
// worst case is byte-identical to the pre-#3255 single-mint behavior.
//
// ctx is used ONLY as the parent of a detached, mcpTokenRefreshTimeout-bounded
// mint context — its cancellation is deliberately not inherited.
func (s *mcpTokenSource) bearer(ctx context.Context) string {
	// (a) No source or no token: the stage is deliberately credential-free
	// (acceptance, ADR-050 decision #2) or the initial fetch failed. Never mint.
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == "" {
		return ""
	}
	now := s.now()
	// (b) Still fresh: no network call.
	if now.Before(s.tokenExpiry.Add(-mcpTokenRefreshSkew)) {
		return s.token
	}
	// (c) A refresh failed recently: back off, return the stale token.
	if now.Before(s.nextAttempt) {
		return s.token
	}

	mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpTokenRefreshTimeout)
	defer cancel()

	// (d) The signing key's 30-minute TTL is SHORTER than the token's 60, so a
	// mint signed with the start-of-stage key would itself be rejected —
	// refresh the key FIRST when it is missing or near its own expiry.
	if s.key == nil || !now.Before(s.key.ExpiresAt.Add(-mcpTokenRefreshSkew)) {
		key, err := s.client.IssueKey(mintCtx, s.runID, 0)
		if err != nil {
			return s.degrade(now, "issue_key")
		}
		s.key = key
	}

	// (e) Mint the token with the (possibly fresh) key.
	tok, err := s.mint(mintCtx)
	if err != nil {
		return s.degrade(now, "fetch_mcp_token")
	}
	s.token = tok.Token
	s.tokenExpiry = tok.ExpiresAt
	s.nextAttempt = time.Time{}
	_, _ = fmt.Fprintf(s.logSink,
		`{"event":"mcp_token_refreshed","run_id":%q,"expires_at":%q}`+"\n",
		s.runID, tok.ExpiresAt.Format(time.RFC3339))
	return s.token
}

// degrade logs a failed refresh, stamps the retry backoff and returns the
// stale token. Caller holds s.mu.
func (s *mcpTokenSource) degrade(now time.Time, step string) string {
	s.nextAttempt = now.Add(mcpTokenRefreshRetryInterval)
	_, _ = fmt.Fprintf(s.logSink,
		`{"event":"mcp_token_refresh_degraded","run_id":%q,"step":%q}`+"\n",
		s.runID, step)
	return s.token
}

// freshMCPToken returns a refreshed run-bound bearer when a token source is
// wired, else fallback unchanged. Callers keep their own `mcpToken == ""`
// guard FIRST, so a stage that never got a token never reaches a refresh.
func (c config) freshMCPToken(ctx context.Context, fallback string) string {
	if c.mcpTokens == nil {
		return fallback
	}
	return c.mcpTokens.bearer(ctx)
}

// freshAgentEnv never adds credentials to an invocation without them.
// Earlier invocations can retain their maps, including across infra retries.
func (c config) freshAgentEnv(ctx context.Context, env map[string]string) map[string]string {
	if token, ok := env["FISHHAWK_API_TOKEN"]; ok && c.mcpTokens != nil {
		env = maps.Clone(env)
		env["FISHHAWK_API_TOKEN"] = c.freshMCPToken(ctx, token)
	}
	return env
}

// primaryAgent tracks actual spawns across the self-retry loop. A failed
// resume can also trigger a second spawn inside invokePrimaryAgent.
type primaryAgent struct {
	agent.Invoker
	cfg     *config
	started bool
}

func (p *primaryAgent) Invoke(ctx context.Context, inv agent.Invocation) (agent.Result, error) {
	if p.started {
		inv.Env = p.cfg.freshAgentEnv(ctx, inv.Env)
	}
	p.started = true
	return p.Invoker.Invoke(ctx, inv)
}
