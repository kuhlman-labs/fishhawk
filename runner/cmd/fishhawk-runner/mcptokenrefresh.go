package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// mcpTokenRefreshSkew is how close to its expiry a stored credential (the
// fhm_ bearer OR the per-run signing key that mints it) may get before
// bearer() re-mints it. Five minutes comfortably exceeds any single
// post-agent call, so a token handed out by bearer() is still valid when the
// request it authorizes lands.
const mcpTokenRefreshSkew = 5 * time.Minute

// mcpTokenRefreshRetryInterval is the minimum gap between refresh attempts
// after a failed renewal or exhausted mint. Otherwise every consumer poll
// during a backend outage could repeat the entire refresh.
const mcpTokenRefreshRetryInterval = 30 * time.Second

// mcpTokenRefreshTimeout bounds one refresh (key renewal and both mints). The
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
	privateKey  ed25519.PrivateKey
	keyExpiry   time.Time
	binding     *upload.MCPTokenBinding
	nextAttempt time.Time
}

// newMCPTokenSource seeds a source with the stage-start token, its expiry and
// the signing key that minted it.
func newMCPTokenSource(client mcpTokenClient, runID, token string, expiry time.Time, key *upload.IssuedKey, logSink io.Writer) *mcpTokenSource {
	s := newAttemptMCPTokenSource(client, runID, key, nil, logSink)
	s.token, s.tokenExpiry = token, expiry
	return s
}

// newAttemptMCPTokenSource pins the prepared checkout and prompt attempt.
// Call mint once before publishing the source, and publish only on success.
func newAttemptMCPTokenSource(client mcpTokenClient, runID string, key *upload.IssuedKey, binding *upload.MCPTokenBinding, logSink io.Writer) *mcpTokenSource {
	if logSink == nil {
		logSink = io.Discard
	}
	s := &mcpTokenSource{client: client, runID: runID, logSink: logSink, now: time.Now}
	if key != nil {
		s.setKey(key)
	}
	if binding != nil {
		pinned := *binding
		s.binding = &pinned
	}
	return s
}

func (s *mcpTokenSource) setKey(key *upload.IssuedKey) {
	s.privateKey = slices.Clone(key.PrivateKey)
	s.keyExpiry = key.ExpiresAt
}

// mint runs before publication or under mu. A successful response supplies a
// bearer only. Legacy peers may accept a tuple without granting reporting.
func (s *mcpTokenSource) mint(ctx context.Context) (*upload.FetchMCPTokenResult, error) {
	if len(s.privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("mcp token: invalid signing key")
	}
	ctx, cancel := context.WithTimeout(ctx, mcpTokenRefreshTimeout)
	defer cancel()
	args := upload.FetchMCPTokenArgs{RunID: s.runID, PrivateKey: s.privateKey, Binding: s.binding}
	first := ctx
	if args.Binding != nil {
		// Reserve half of the remaining budget after any key renewal for
		// one independently signed, zero-byte request.
		deadline, _ := ctx.Deadline()
		var stop context.CancelFunc
		first, stop = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer stop()
	}
	tok, err := s.client.FetchMCPToken(first, args)
	if err != nil && args.Binding != nil {
		// Retire a refused tuple even when ordinary issuance also fails.
		// Other errors leave it pinned until the next scheduled refresh.
		if _, refused := errors.AsType[*upload.MCPTokenBindingError](err); refused {
			s.binding = nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		_, _ = fmt.Fprintln(s.logSink, `{"event":"mcp_token_binding_fallback"}`)
		args.Binding = nil
		tok, err = s.client.FetchMCPToken(ctx, args)
	}
	if err != nil {
		return nil, err
	}
	s.token, s.tokenExpiry = tok.Token, tok.ExpiresAt
	return tok, nil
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
	if len(s.privateKey) != ed25519.PrivateKeySize || !now.Before(s.keyExpiry.Add(-mcpTokenRefreshSkew)) {
		key, err := s.client.IssueKey(mintCtx, s.runID, 0)
		if err != nil || key == nil {
			return s.degrade(now, "issue_key")
		}
		s.setKey(key)
	}

	// (e) Mint the token with the (possibly fresh) key.
	tok, err := s.mint(mintCtx)
	if err != nil {
		return s.degrade(now, "fetch_mcp_token")
	}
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
