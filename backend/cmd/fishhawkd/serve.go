package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"os/signal"
	"sort"
	"syscall"

	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/alerttrigger"
	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/anthropic"
	"github.com/kuhlman-labs/fishhawk/backend/internal/antigravity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	authpkg "github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/basedelta"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/childcompletion"
	"github.com/kuhlman-labs/fishhawk/backend/internal/claudecode"
	"github.com/kuhlman-labs/fishhawk/backend/internal/codex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegationconfirm"
	"github.com/kuhlman-labs/fishhawk/backend/internal/deployreconciler"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures"
	"github.com/kuhlman-labs/fishhawk/backend/internal/digest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	dispatchwatchdog "github.com/kuhlman-labs/fishhawk/backend/internal/dispatchwatchdog"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegithub "github.com/kuhlman-labs/fishhawk/backend/internal/forge/github"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githuboidc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/gitlabclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/invariantmonitor"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/jiraclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergeoutcome"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergereconciler"
	"github.com/kuhlman-labs/fishhawk/backend/internal/modeloracle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/onboarding"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/precedent"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/reactionpoller"
	"github.com/kuhlman-labs/fishhawk/backend/internal/refinement"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repoacl"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/reviewresolver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/role"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scheduler"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	slapkg "github.com/kuhlman-labs/fishhawk/backend/internal/sla"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spendalert"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stallwatch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/userreport"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"

	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// defaultPlanReviewTimeout is the #606 code default for the per-invocation
// plan-review bound — raised from 60s to 300s to cover review of large
// standard_v1 plans. It is the single source for BOTH the
// FISHHAWKD_PLAN_REVIEW_TIMEOUT flag fallback and the startup warn threshold
// so the two can never drift (#664).
const defaultPlanReviewTimeout = 300 * time.Second

// resolveMCPRouteMode normalizes the --mcp-route / FISHHAWKD_MCP_ROUTE
// value onto the server.Config.MCPRoute contract (ADR-076 / #2390).
//
// Exactly "on" and "off" are accepted (case-insensitive, surrounding
// whitespace trimmed); empty means "on" so an unset env var keeps the
// route served. Anything else is an ERROR, not a silent fallback: an
// operator who wrote --mcp-route=disabled intending to close the surface
// must have the process refuse to start rather than discover later that
// the route was served all along.
func resolveMCPRouteMode(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", "on":
		return "on", nil
	case "off":
		return "off", nil
	default:
		return "", fmt.Errorf("--mcp-route must be on or off; got %q", raw)
	}
}

// resolveOAuthIssuer validates the --oauth-issuer / FISHHAWKD_OAUTH_ISSUER value
// (ADR-076 slice 3, #2436). An EMPTY value leaves the AS off (returns ""). A
// non-empty value must parse as an oauthas.ParseIssuer https issuer AND be
// ORIGIN-ONLY (no path): the metadata route is registered at the fixed
// well-known path GET /.well-known/oauth-authorization-server, and RFC 8414 §3.1
// forms the well-known URI for a PATH-BEARING issuer by inserting the well-known
// segment between host and path — so an issuer with a path advertises a
// discovery location the registered route does not serve (CONDITION 4). Like
// resolveMCPRouteMode, this fails LOUD: an operator who configured an issuer
// expecting the AS to serve must be told, not silently disabled.
func resolveOAuthIssuer(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	issuer, err := oauthas.ParseIssuer(raw)
	if err != nil {
		return "", fmt.Errorf("--oauth-issuer is not a valid RFC 8414 https issuer: %w", err)
	}
	u, err := url.Parse(issuer.String())
	if err != nil {
		return "", fmt.Errorf("--oauth-issuer could not be parsed: %w", err)
	}
	if u.Path != "" {
		return "", fmt.Errorf("--oauth-issuer must be origin-only (no path); got %q — a path-bearing issuer's RFC 8414 discovery URL is not served by the fixed /.well-known/oauth-authorization-server route", raw)
	}
	return issuer.String(), nil
}

// resolveOAuthResource validates the --oauth-resource value. Empty is allowed
// (the AS defaults it to <issuer>/mcp); a non-empty but unparseable value fails
// loud, the same posture resolveOAuthIssuer takes for a bad issuer.
func resolveOAuthResource(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if _, err := oauthas.ParseResourceIdentifier(raw); err != nil {
		return "", fmt.Errorf("--oauth-resource is not a valid RFC 8707 resource identifier: %w", err)
	}
	return raw, nil
}

// newOAuthCIMDFetcher constructs the ONE long-lived CIMD fetcher the AS uses
// (so #2429's per-Fetcher cache cap applies as designed) WHENEVER an issuer is
// configured, and nil otherwise. This is the production half of FIX 2 (#2436):
// it makes the nil-fetcher misconfigured verdict unreachable in production, so
// the server-side nil-fetcher guard exists purely as an embedder check.
func newOAuthCIMDFetcher(issuerResolved string) *oauthas.Fetcher {
	if issuerResolved == "" {
		return nil
	}
	return &oauthas.Fetcher{}
}

// oauthCIMDLimiterFlags carries the five #2441 knobs — the CIMD outbound-fetch
// limiter's per-source and global burst/interval, plus the loopback gate — as
// live *flag pointers.
type oauthCIMDLimiterFlags struct {
	rateBurst          *int
	rateInterval       *time.Duration
	globalRateBurst    *int
	globalRateInterval *time.Duration
	requireLoopback    *bool
}

// registerOAuthCIMDLimiterFlags registers the five #2441 knobs on fs with their
// production names, env fallbacks, and defaults, and returns the resolved
// pointers. runServe AND serve_test.go both drive THIS function, so the
// registered defaults are pinned by the same code the daemon runs: a misspelled/
// deleted flag, a broken flag-over-env precedence, or a flipped default (e.g.
// the loopback gate to true, or the source burst to 50) fails the test here —
// which a test duplicating the default literals could not catch (#2441 fix-up).
func registerOAuthCIMDLimiterFlags(fs *flag.FlagSet) *oauthCIMDLimiterFlags {
	f := &oauthCIMDLimiterFlags{}
	f.rateBurst = fs.Int("oauth-cimd-rate-burst", envOrInt("FISHHAWKD_OAUTH_CIMD_RATE_BURST", 5),
		"per-source burst for the OAuth CIMD outbound-fetch limiter (#2441); a source may burst this many store-miss client resolutions. Zero/negative resolves to the default")
	f.rateInterval = fs.Duration("oauth-cimd-rate-interval", envOrDuration("FISHHAWKD_OAUTH_CIMD_RATE_INTERVAL", 10*time.Second),
		"per-source refill interval for the OAuth CIMD limiter: one token is regained per interval")
	f.globalRateBurst = fs.Int("oauth-cimd-global-rate-burst", envOrInt("FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST", 30),
		"GLOBAL burst for the OAuth CIMD limiter — the ceiling that bounds total outbound fetch rate when an attacker rotates across a /64. Zero/negative resolves to the default")
	f.globalRateInterval = fs.Duration("oauth-cimd-global-rate-interval", envOrDuration("FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_INTERVAL", time.Second),
		"GLOBAL refill interval for the OAuth CIMD limiter: one global token is regained per interval")
	// DEFAULT FALSE is the scope decision, so it gets its own note: an
	// on-by-default gate would 403 the #2439 / #1642 / #2032 live walks the
	// moment it shipped. The limiter above protects the operator who has NOT
	// thrown this switch.
	f.requireLoopback = fs.Bool("oauth-require-loopback",
		envOr("FISHHAWKD_OAUTH_REQUIRE_LOOPBACK", "false") == "true",
		"code-enforced loopback gate for the OAuth AS (#2441): when set, all four OAuth routes answer 403 oauth_as_loopback_only unless the listener is loopback. OFF by default so it does not silently 403 the live-walk deployments that need a public bind")
	return f
}

// planReviewTimeoutBelowDefault reports whether the effective plan-review
// timeout is below the #606 floor (defaultPlanReviewTimeout). Extracted as a
// pure predicate so the below/equal/above boundary is unit-testable without
// capturing startup logs (#664).
func planReviewTimeoutBelowDefault(configured time.Duration) bool {
	return configured < defaultPlanReviewTimeout
}

// planReviewerOptions carries the resolved flag/env values that select and
// configure the plan-review adapters. Grouping them lets resolvePlanReviewers
// be a pure function the selection-seam test can drive without booting a
// server.
type planReviewerOptions struct {
	anthropicAPIKey           string
	planReviewModel           string
	enableLocalClaudeReviewer bool
	localClaudeBinary         string
	localClaudeModel          string
	enableCodexReviewer       bool
	codexBinary               string
	codexModel                string
	codexEffort               string
	openAIAPIKey              string
	enableAntigravityReviewer bool
	antigravityBinary         string
	antigravityModel          string
	antigravityEffort         string
	geminiAPIKey              string
	planReviewMaxTokens       int
	planReviewMaxRetries      int
	planReviewTimeout         time.Duration
	// reviewerEnvPassthrough is the operator-configured list of EXACT env var
	// names appended to each subprocess adapter's scrub allow-list (#2486). It
	// governs the claudecode and codex adapters only — the anthropic SDK adapter
	// spawns no subprocess. Empty is the default (built-in allow-list only).
	reviewerEnvPassthrough []string
	// modelBaseURL / modelAPIKey are the region-scoped inference endpoint and
	// credential (ADR-062, E44.7 / #1831). They govern the Anthropic SDK
	// adapter only — the claudecode and codex adapters are subprocesses whose
	// endpoint is the CLI's own configuration, not ours. Both empty is the
	// single-cell posture: the SDK default endpoint, the anthropic API key.
	modelBaseURL string
	modelAPIKey  string
	// homeRegion is FISHHAWKD_HOME_REGION: the region THIS cell serves. It is
	// what makes the fail-closed refusal below key on the cell being
	// region-scoped rather than on the inference config alone (#2107). Empty is
	// every deployment today — a non-region-scoped cell — for which
	// resolvePlanReviewers behaves byte-for-byte as before (the subprocess
	// fall-through is preserved).
	homeRegion string
	// modelOracle is the deployment's model-id snapshot seam (#3578). For()
	// consults it to reject a reviewer whose RESOLVED model (spec value, or the
	// provider's deployment default when the spec omits one) is absent from a
	// FRESH snapshot, the same authoritative-absence rule the run-create path
	// applies. Nil is fail-open — byte-identical to the pre-#3578 behaviour — so
	// leaving it unset never turns into a false rejection or a boot blocker.
	modelOracle modeloracle.ModelOracle
}

// regionScoped reports whether this cell is region-scoped: FISHHAWKD_HOME_REGION
// is set (#2107). The fail-closed refusal in resolvePlanReviewers keys on this,
// so a cell with HOME_REGION unset (every deployment today) is never affected
// and the existing subprocess fall-through is preserved byte-for-byte.
func (p *planReviewerOptions) regionScoped() bool {
	return p.homeRegion != ""
}

// regionInferenceFullyConfigured reports whether in-region inference is fully
// configured: BOTH FISHHAWKD_MODEL_BASE_URL and FISHHAWKD_MODEL_API_KEY are set
// (#2107). Only then can the anthropic SDK adapter reach a region-pinned
// endpoint with a region credential.
func (p *planReviewerOptions) regionInferenceFullyConfigured() bool {
	return p.modelBaseURL != "" && p.modelAPIKey != ""
}

// anyReviewerConfigured reports whether ANY reviewer adapter is configured and
// would therefore actually run — and, being a plan/implement-review adapter,
// egress residency-sensitive review text (#2107). A region-scoped cell with no
// reviewer configured has no egress risk and still boots (the existing
// configured==0 warning path is unchanged), so the refusal gates on this.
func (p *planReviewerOptions) anyReviewerConfigured() bool {
	return p.anthropicAPIKey != "" || p.enableLocalClaudeReviewer || p.enableCodexReviewer || p.enableAntigravityReviewer
}

// inferenceAPIKey resolves the credential the Anthropic SDK adapter presents.
// The region-scoped key wins when set; otherwise the deployment's
// FISHHAWKD_ANTHROPIC_API_KEY is used unchanged. It is deliberately NOT part of
// the adapter-selection precedence in Default(): a region key alone does not
// turn the anthropic reviewer on, it only redirects the credential of a
// reviewer that FISHHAWKD_ANTHROPIC_API_KEY already selected.
//
// The fallback is confined to the DEFAULT endpoint. A configured
// FISHHAWKD_MODEL_BASE_URL with no FISHHAWKD_MODEL_API_KEY is half-configured,
// and falling back there would send the deployment's Anthropic credential —
// along with plan and review text — to an operator-supplied host. That is
// secret exfiltration via configurable egress, so it fails closed with an empty
// credential and a startup warning naming the missing key. Returning "" is
// backed by anthropic.NewClient neutralizing the SDK's ambient credential
// sources (option.WithoutEnvironmentDefaults) whenever the resolved key is
// empty, so no ambient ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN autoloaded from
// the deployment shell reaches the operator endpoint either — the protection is
// the neutralized adapter, not merely an endpoint that refuses an uncredentialed
// call (#2108).
func (p *planReviewerOptions) inferenceAPIKey() string {
	if p.regionKeyWithoutEndpoint() {
		return ""
	}
	if p.modelAPIKey != "" {
		return p.modelAPIKey
	}
	if p.modelBaseURL != "" {
		return ""
	}
	return p.anthropicAPIKey
}

// regionKeyWithoutEndpoint reports the MIRROR half-configured posture:
// FISHHAWKD_MODEL_API_KEY set with no FISHHAWKD_MODEL_BASE_URL. The SDK then
// falls back to its global default endpoint, so the region-scoped credential
// AND the plan/implement-review text it authenticates — the residency-sensitive
// payload the region endpoint exists to contain — would egress outside the
// region. Withholding the credential alone is not enough here: the request
// body still travels. So this posture withholds the anthropic SDK adapter
// ENTIRELY (Default skips it, For refuses it by name), which is the only way
// the cell sends nothing at all.
func (p *planReviewerOptions) regionKeyWithoutEndpoint() bool {
	return p.modelAPIKey != "" && p.modelBaseURL == ""
}

// anthropicConfigured reports whether the Anthropic SDK adapter may serve:
// selected by FISHHAWKD_ANTHROPIC_API_KEY and not withheld by the
// half-configured region posture above.
func (p *planReviewerOptions) anthropicConfigured() bool {
	return p.anthropicAPIKey != "" && !p.regionKeyWithoutEndpoint()
}

// planReviewerSet implements server.ReviewerSet over the deployment's
// resolved reviewer options (#955). Every adapter whose config is present is
// available concurrently: Default() serves the bare `agent: N` count form via
// the historical precedence (anthropic > claudecode > codex), and For()
// resolves a spec-declared {provider, model} reviewer. Adapters are
// constructed per call — NewReviewer for all three backends only populates a
// config struct (no I/O, no shared mutable state), so building a
// model-overridden instance per resolve is cheap and keeps the set stateless.
type planReviewerSet struct {
	opts planReviewerOptions
	// lookPath resolves a reviewer CLI's executable name or path, defaulting
	// to exec.LookPath when nil so every existing construction site
	// (&planReviewerSet{opts: ...}) keeps working unchanged. Injectable so the
	// PATH precondition in For() is testable without installing a binary.
	lookPath func(string) (string, error)
}

// resolveBinary is the PATH precondition for the two SUBPROCESS reviewer
// providers (#3583). claudecode and codex are spawned by fishhawkd itself
// (server.reviewGrounding -> claudecode/codex Client builds an exec.Cmd), so a
// deployment whose image carries no such CLI — the shipped runtime image is
// gcr.io/distroless/static-debian12:nonroot — converts an honest
// "available: false" into a false "available: true" the moment the enabling
// flag is set. Resolving the binary here fails closed instead, with the same
// error SHAPE as the sibling unconfigured-provider and verifyModel refusals, so
// the doctor reviewers rung, run-create's unavailableSpecReviewers
// (reviewer_capability_unavailable) and the review dispatch loop all inherit it
// with no change of their own.
//
// configured is the operator-supplied binary name or path; fallback is the
// adapter's own DefaultBinary constant, substituted when configured is empty
// because claudecode.NewClient/codex.NewClient do exactly that — so the check
// validates the binary that WILL be spawned, not a different one.
func (p *planReviewerSet) resolveBinary(provider, configured, fallback string) error {
	name := configured
	if name == "" {
		name = fallback
	}
	look := p.lookPath
	if look == nil {
		look = exec.LookPath
	}
	if _, err := look(name); err != nil {
		return fmt.Errorf("reviewer provider %q is enabled but its CLI %q was not found on PATH: %w. "+
			"This provider is a subprocess fishhawkd spawns; the shipped runtime image is distroless and ships no agent CLIs, "+
			"so a container deployment cannot run it. Use a reviewer with provider \"anthropic\" (set FISHHAWKD_ANTHROPIC_API_KEY), "+
			"or run fishhawkd on a host that has %q on PATH", provider, name, err, name)
	}
	return nil
}

func (p *planReviewerSet) newAnthropic(model string) server.PlanReviewer {
	reviewer := anthropic.NewReviewer(anthropic.Config{
		// Region-scoped inference (ADR-062, E44.7 / #1831): both the endpoint
		// and the credential come from the cell's own config, so plan- and
		// implement-review text for this cell's accounts never leaves the
		// region. Both empty is the single-cell posture (SDK default endpoint,
		// deployment anthropic key) — byte-identical to before.
		APIKey:    p.opts.inferenceAPIKey(),
		BaseURL:   p.opts.modelBaseURL,
		Model:     model,
		MaxTokens: p.opts.planReviewMaxTokens,
		Timeout:   p.opts.planReviewTimeout,
	})
	// Apply the env-resolved decode-retry budget (#901): a 200-response
	// carrying structurally-malformed verdict JSON re-rolls the Messages
	// call, bounded by the same FISHHAWKD_PLAN_REVIEW_MAX_RETRIES value the
	// subprocess adapters use.
	reviewer.SetMaxRetries(p.opts.planReviewMaxRetries)
	return reviewer
}

func (p *planReviewerSet) newClaudeCode(model, reasoningEffort string) server.PlanReviewer {
	reviewer := claudecode.NewReviewer(claudecode.Config{
		Binary: p.opts.localClaudeBinary,
		Model:  model,
		// The spec's reviewers.agents[i].reasoning_effort, verbatim (#3896).
		// There is NO deployment-default rung: FISHHAWKD_CODEX_REASONING_EFFORT
		// is codex-scoped, so an empty spec value spawns with no --effort.
		ReasoningEffort: reasoningEffort,
		MaxTokens:       p.opts.planReviewMaxTokens,
		Timeout:         p.opts.planReviewTimeout,
		EnvPassthrough:  p.opts.reviewerEnvPassthrough,
	})
	// Apply the env-resolved retry budget past NewClient's zero->1
	// normalisation: an explicit 0 means retry disabled (single attempt),
	// which the constructor alone cannot express.
	reviewer.SetMaxRetries(p.opts.planReviewMaxRetries)
	return reviewer
}

func (p *planReviewerSet) newCodex(model, reasoningEffort string) server.PlanReviewer {
	reviewer := codex.NewReviewer(codex.Config{
		Binary: p.opts.codexBinary,
		APIKey: p.opts.openAIAPIKey,
		Model:  model,
		// Reasoning effort is now a per-reviewer ladder (#1493): the spec's
		// reviewers.agents[i].reasoning_effort wins over the deployment default
		// (FISHHAWKD_CODEX_REASONING_EFFORT). The caller resolves the rung; this
		// constructor carries the resolved value verbatim.
		ReasoningEffort: reasoningEffort,
		MaxTokens:       p.opts.planReviewMaxTokens,
		Timeout:         p.opts.planReviewTimeout,
		EnvPassthrough:  p.opts.reviewerEnvPassthrough,
	})
	reviewer.SetMaxRetries(p.opts.planReviewMaxRetries)
	return reviewer
}

func (p *planReviewerSet) newAntigravity(model, reasoningEffort string) server.PlanReviewer {
	reviewer := antigravity.NewReviewer(antigravity.Config{
		Binary:          p.opts.antigravityBinary,
		APIKey:          p.opts.geminiAPIKey,
		Model:           model,
		ReasoningEffort: reasoningEffort,
		MaxTokens:       p.opts.planReviewMaxTokens,
		Timeout:         p.opts.planReviewTimeout,
		EnvPassthrough:  p.opts.reviewerEnvPassthrough,
	})
	reviewer.SetMaxRetries(p.opts.planReviewMaxRetries)
	return reviewer
}

// resolveAntigravityEffort applies the per-reviewer reasoning-effort ladder for
// the antigravity adapter (ADR-162 / #6098): deployment default
// (FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT) < spec reasoning_effort.
func (p *planReviewerSet) resolveAntigravityEffort(specEffort string) string {
	return server.ResolveReviewerReasoningEffort(p.opts.antigravityEffort, specEffort).Value
}

// Default returns the precedence-selected adapter for the bare `agent: N`
// count form (anthropic > claudecode > codex — unchanged from the
// single-adapter era), or a literal nil interface (never a typed-nil) when
// no backend is configured, so the server's Default()==nil guard stays
// correct.
//
// Deliberately NOT gated by the resolveBinary PATH precondition For() applies
// (#3583): Default() has no error channel, so it cannot refuse. A deployment
// that enables claudecode/codex with no such CLI on PATH still gets a
// constructed adapter here and fails at spawn time with the adapter's own
// "binary not found" error, exactly as before. The residual is test-pinned
// (TestPlanReviewerSetForRequiresBinaryOnPATH/default_is_not_path_gated) so a
// future change to it is deliberate.
func (p *planReviewerSet) Default() server.PlanReviewer {
	switch {
	case p.opts.anthropicConfigured():
		return p.newAnthropic(p.opts.planReviewModel)
	case p.opts.enableLocalClaudeReviewer:
		// Bare count form carries no spec reasoning_effort, and claudecode has
		// no deployment default (#3896): no --effort, byte-identical to today.
		return p.newClaudeCode(p.opts.localClaudeModel, "")
	case p.opts.enableCodexReviewer:
		// Bare count form carries no spec reasoning_effort — resolve to the
		// deployment default (#1493), byte-identical to today.
		return p.newCodex(p.opts.codexModel, p.resolveCodexEffort(""))
	case p.opts.enableAntigravityReviewer:
		return p.newAntigravity(p.opts.antigravityModel, p.resolveAntigravityEffort(""))
	default:
		return nil
	}
}

// resolveCodexEffort applies the per-reviewer reasoning-effort ladder for the
// codex adapter (#1493): the spec-declared value wins over the deployment
// default (FISHHAWKD_CODEX_REASONING_EFFORT), an empty spec value falls back to
// the env default, and both-empty carries no override (the codex CLI then
// inherits the host ~/.codex config, byte-identical to today). It routes
// through the exported server chokepoint so the env-default rung resolves the
// same way the spec rung does.
func (p *planReviewerSet) resolveCodexEffort(specEffort string) string {
	return server.ResolveReviewerReasoningEffort(p.opts.codexEffort, specEffort).Value
}

// For resolves one spec-declared reviewer (reviewers.agents[i]) to its
// adapter, constructed with the requested model. An empty model falls back
// to that provider's deployment-configured default model. The optional
// reasoningEffort (first variadic value, empty when omitted) is the spec's
// reviewers.agents[i].reasoning_effort. The codex branch resolves it through
// the per-reviewer ladder (#1493: deployment default
// FISHHAWKD_CODEX_REASONING_EFFORT < spec value), so an empty spec value falls
// back to the env default exactly as today. The claudecode branch passes the
// spec value VERBATIM as `--effort` (#3896) with no env fall-through — the
// codex env default stays codex-scoped, and an empty value spawns with no
// --effort. The anthropic (API) branch accepts and ignores it (its adapter
// takes no reasoning-effort parameter). Errors when the provider is not
// configured in this deployment, naming the env knob that enables it.
func (p *planReviewerSet) For(provider, model string, reasoningEffort ...string) (server.PlanReviewer, error) {
	effort := ""
	if len(reasoningEffort) > 0 {
		effort = reasoningEffort[0]
	}
	switch provider {
	case "anthropic":
		if p.opts.regionKeyWithoutEndpoint() {
			return nil, fmt.Errorf("reviewer provider %q is withheld: FISHHAWKD_MODEL_API_KEY is set without FISHHAWKD_MODEL_BASE_URL, "+
				"which would send the region-scoped credential and the review text to the SDK's global default endpoint; "+
				"set FISHHAWKD_MODEL_BASE_URL to the region endpoint, or unset FISHHAWKD_MODEL_API_KEY", provider)
		}
		if p.opts.anthropicAPIKey == "" {
			return nil, fmt.Errorf("reviewer provider %q is not configured: set FISHHAWKD_ANTHROPIC_API_KEY", provider)
		}
		if model == "" {
			model = p.opts.planReviewModel
		}
		if err := p.verifyModel(provider, model); err != nil {
			return nil, err
		}
		return p.newAnthropic(model), nil
	case "claudecode":
		if !p.opts.enableLocalClaudeReviewer {
			return nil, fmt.Errorf("reviewer provider %q is not configured: set FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER", provider)
		}
		// Ordering is load-bearing (#3583): the flag refusal above still wins
		// when the flag is OFF (an operator who never enabled the provider must
		// not be told about PATH), and the PATH check runs BEFORE verifyModel so
		// a deployment that cannot spawn the CLI at all is not first told its
		// model is wrong.
		if err := p.resolveBinary(provider, p.opts.localClaudeBinary, claudecode.DefaultBinary); err != nil {
			return nil, err
		}
		if model == "" {
			model = p.opts.localClaudeModel
		}
		if err := p.verifyModel(provider, model); err != nil {
			return nil, err
		}
		return p.newClaudeCode(model, effort), nil
	case "codex":
		if !p.opts.enableCodexReviewer {
			return nil, fmt.Errorf("reviewer provider %q is not configured: set FISHHAWKD_ENABLE_CODEX_REVIEWER", provider)
		}
		// Same load-bearing ordering as the claudecode branch above.
		if err := p.resolveBinary(provider, p.opts.codexBinary, codex.DefaultBinary); err != nil {
			return nil, err
		}
		if model == "" {
			model = p.opts.codexModel
		}
		if err := p.verifyModel(provider, model); err != nil {
			return nil, err
		}
		return p.newCodex(model, p.resolveCodexEffort(effort)), nil
	case "antigravity":
		if !p.opts.enableAntigravityReviewer {
			return nil, fmt.Errorf("reviewer provider %q is not configured: set FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER", provider)
		}
		if err := p.resolveBinary(provider, p.opts.antigravityBinary, antigravity.DefaultBinary); err != nil {
			return nil, err
		}
		if model == "" {
			model = p.opts.antigravityModel
		}
		if err := p.verifyModel(provider, model); err != nil {
			return nil, err
		}
		return p.newAntigravity(model, p.resolveAntigravityEffort(effort)), nil
	default:
		return nil, fmt.Errorf("unknown reviewer provider %q (expected anthropic, claudecode, codex, or antigravity)", provider)
	}
}

// ResolvedReviewerModel reports the deployment default model For() resolves for
// provider when the spec omits the reviewer model — the same per-provider
// default the For() branches fall back to. It implements the server's optional
// reviewerModelDefaulter seam so the doctor reviewers rung can compute the
// model-id honesty fields for an omitted model against the id that will actually
// run (condition 2 / #3578). An unknown provider, or a provider whose default is
// unset, returns ("", false) so the rung keeps the "not computed" state.
func (p *planReviewerSet) ResolvedReviewerModel(provider string) (string, bool) {
	switch provider {
	case "anthropic":
		return p.opts.planReviewModel, p.opts.planReviewModel != ""
	case "claudecode":
		return p.opts.localClaudeModel, p.opts.localClaudeModel != ""
	case "codex":
		return p.opts.codexModel, p.opts.codexModel != ""
	case "antigravity":
		return p.opts.antigravityModel, p.opts.antigravityModel != ""
	default:
		return "", false
	}
}

// verifyModel rejects a reviewer whose RESOLVED model is authoritatively absent
// from a fresh snapshot (#3578). It runs AFTER each branch has resolved the
// effective model — the spec value, or the provider's deployment default when
// the spec omitted one — so a bad DEPLOYMENT DEFAULT is caught exactly as a bad
// explicit model is. Only modeloracle.ModelRejected returns an error; a nil
// oracle, a stale snapshot, or a provider with no snapshot all resolve to
// ModelUnverifiable and proceed unchanged (fail-open). The error shape matches
// the unconfigured-provider errors above so run-create
// (unavailableSpecReviewers → reviewer_capability_unavailable), the review
// dispatch loop, and the doctor rung all inherit the did-you-mean message.
//
// Cost is a map lookup: Cached.Snapshot never fetches (fetches happen only in
// Refresh/Run), so this adds no network call to a reviewer resolution.
func (p *planReviewerSet) verifyModel(provider, model string) error {
	v := modeloracle.Verify(context.Background(), p.opts.modelOracle, provider, model)
	if v.Status == modeloracle.ModelRejected {
		// Wrap the verdict so a cross-package caller (the doctor reviewers rung)
		// can recover the RESOLVED model + did-you-mean via errors.As — the run
		// path and the log read only the rendered string (#3578).
		return fmt.Errorf("reviewer provider %q model %q is not available: %w", provider, model, modeloracle.RejectedError{Verdict: v})
	}
	return nil
}

// resolvePlanReviewers builds the server.ReviewerSet from opts and logs every
// configured adapter at startup (#955). Unlike the pre-#955 single-adapter
// resolver, ALL configured backends are concurrently available to the
// heterogeneous reviewers.agents spec form; the bare count form keeps the
// historical precedence via Default().
//
// It returns a non-nil error — a fail-closed startup refusal (#2107) — in
// exactly one posture: the cell is REGION-SCOPED (FISHHAWKD_HOME_REGION set),
// its in-region inference is NOT fully configured (FISHHAWKD_MODEL_BASE_URL and
// FISHHAWKD_MODEL_API_KEY not both set), AND a reviewer adapter is configured.
// There, no reviewer can run without egressing residency-sensitive review text
// outside the region: a claudecode/codex subprocess would egress via its own
// unverified global endpoint, and the anthropic SDK adapter would either be
// withheld (mirror half-config) or run against the global default endpoint. The
// guard keys on the cell being region-scoped, not on the inference config
// alone: when FISHHAWKD_HOME_REGION is UNSET (every deployment today), this
// returns (set, nil) unchanged, preserving the existing regionKeyWithoutEndpoint
// withhold-and-warn and the subprocess fall-through byte-for-byte.
func resolvePlanReviewers(opts planReviewerOptions, logger *slog.Logger) (server.ReviewerSet, error) {
	set := &planReviewerSet{opts: opts, lookPath: exec.LookPath}
	if opts.regionScoped() && !opts.regionInferenceFullyConfigured() && opts.anyReviewerConfigured() {
		var missing []string
		if opts.modelBaseURL == "" {
			missing = append(missing, "FISHHAWKD_MODEL_BASE_URL")
		}
		if opts.modelAPIKey == "" {
			missing = append(missing, "FISHHAWKD_MODEL_API_KEY")
		}
		joined := strings.Join(missing, " and ")
		// The error is returned (not logged here) so the serve() call site is the
		// single, distinctive point that logs the refusal and returns exitFailure
		// (#2107). Keeping the log at the call site — not the resolver — makes the
		// boot-refusal falsifiable: a call site that discarded this error would
		// emit no refusal log at all, which the call-site test asserts on.
		return nil, fmt.Errorf("region-scoped cell (FISHHAWKD_HOME_REGION=%s) has incompletely-configured in-region inference: %s not set. "+
			"A configured reviewer adapter would egress residency-sensitive plan/implement-review text outside the region "+
			"(a claudecode/codex/antigravity subprocess via its own unverified global endpoint; the anthropic SDK adapter via the SDK's global default endpoint), "+
			"so this cell will not run ANY reviewer. Set %s to the region-scoped inference endpoint and credential, "+
			"or unset FISHHAWKD_HOME_REGION to run a non-region-scoped deployment", opts.homeRegion, joined, joined)
	}
	configured := 0
	if opts.anthropicConfigured() {
		configured++
		logger.Info("plan review adapter configured",
			slog.String("adapter", "anthropic"),
			slog.String("model", opts.planReviewModel),
			slog.Int("max_tokens", opts.planReviewMaxTokens),
			slog.Int("max_retries", opts.planReviewMaxRetries),
			slog.Duration("timeout", opts.planReviewTimeout))
	}
	if opts.enableLocalClaudeReviewer {
		configured++
		logger.Info("plan review adapter configured",
			slog.String("adapter", "claudecode"),
			slog.String("binary", opts.localClaudeBinary),
			slog.String("model", opts.localClaudeModel),
			slog.Int("max_tokens", opts.planReviewMaxTokens),
			slog.Int("max_retries", opts.planReviewMaxRetries),
			slog.Duration("timeout", opts.planReviewTimeout))
	}
	if opts.enableCodexReviewer {
		configured++
		logger.Info("plan review adapter configured",
			slog.String("adapter", "codex"),
			slog.String("binary", opts.codexBinary),
			slog.String("model", opts.codexModel),
			slog.String("reasoning_effort", opts.codexEffort),
			slog.Int("max_tokens", opts.planReviewMaxTokens),
			slog.Int("max_retries", opts.planReviewMaxRetries),
			slog.Duration("timeout", opts.planReviewTimeout))
	}
	if opts.enableAntigravityReviewer {
		configured++
		logger.Info("plan review adapter configured",
			slog.String("adapter", "antigravity"),
			slog.String("binary", opts.antigravityBinary),
			slog.String("model", opts.antigravityModel),
			slog.String("reasoning_effort", opts.antigravityEffort),
			slog.Int("max_tokens", opts.planReviewMaxTokens),
			slog.Int("max_retries", opts.planReviewMaxRetries),
			slog.Duration("timeout", opts.planReviewTimeout))
	}
	if configured == 0 {
		// #574 / ADR-027: tightened from the plain "gateless" warning so the
		// operator can predict what a workflow declaring reviewers.agent > 0
		// will do with no reviewer wired — fail dispatch up front in gating
		// mode, skip with an audit trail in advisory mode.
		logger.Warn("plan-review agent not configured (set FISHHAWKD_ANTHROPIC_API_KEY, or FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER, or FISHHAWKD_ENABLE_CODEX_REVIEWER, or FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER for local mode, to enable); any workflow declaring reviewers.agent > 0 will fail dispatch in gating mode and skip with a plan_review_skipped audit entry in advisory mode")
	}
	if opts.modelBaseURL != "" {
		// Log the endpoint, never the key. Both review paths (plan and
		// implement) share this adapter, so one line covers both.
		logger.Info("region-scoped inference endpoint configured",
			slog.String("base_url", opts.modelBaseURL),
			slog.Bool("region_scoped_key", opts.modelAPIKey != ""),
			slog.String("ref", "#1831"))
		if opts.modelAPIKey == "" {
			logger.Warn("FISHHAWKD_MODEL_BASE_URL is set without FISHHAWKD_MODEL_API_KEY; the anthropic reviewer will present NO credential to that endpoint and its calls will fail. FISHHAWKD_ANTHROPIC_API_KEY is deliberately not sent to a non-default endpoint — set FISHHAWKD_MODEL_API_KEY to the region-scoped key",
				slog.String("base_url", opts.modelBaseURL),
				slog.String("ref", "#1831"))
		}
	}
	if opts.regionKeyWithoutEndpoint() {
		// The mirror half-configuration, and the louder of the two: here the
		// failure mode is egress, not a refused call.
		logger.Warn("FISHHAWKD_MODEL_API_KEY is set without FISHHAWKD_MODEL_BASE_URL; the anthropic reviewer is WITHHELD rather than pointed at the SDK's global default endpoint, which would send the region-scoped credential and the plan/implement-review text outside this region. Set FISHHAWKD_MODEL_BASE_URL to the region-scoped inference endpoint, or unset FISHHAWKD_MODEL_API_KEY to run on the default endpoint with FISHHAWKD_ANTHROPIC_API_KEY",
			slog.String("ref", "#1831"))
	}
	return set, nil
}

// runRepoCASWiringError is the boot-time refusal for a run repository that
// cannot serve the reap path (#2672). It is a STARTUP check, never per-request:
// runServe calls it exactly once, immediately before server.New, after every
// decorator has been applied to cfg.RunRepo.
//
//   - A nil repo returns nil: a database-less boot legitimately leaves RunRepo
//     nil and the reap endpoint already answers 503 reap_failure_unconfigured.
//   - A repo implementing runpkg.StageCASTransitioner returns nil (production
//     postgresRepo always does — guaranteed by the compile-time assertion in
//     run/postgres.go).
//   - Any other non-nil repo returns an error naming the concrete type and the
//     missing interface: the reap path would refuse EVERY report at runtime
//     (failStageForReap → errReapRepoNotCAS → 503 reap_failure_repo_not_cas)
//     rather than degrade to run.FailStage, which could destroy a live park. So
//     this cell refuses to boot rather than run a daemon whose reap path is
//     inert.
//
// The error is RETURNED (not logged here) so the runServe call site is the
// single distinctive point that logs the refusal and returns exitFailure,
// mirroring the #2107 resolvePlanReviewers convention.
func runRepoCASWiringError(repo runpkg.Repository) error {
	if repo == nil {
		return nil
	}
	if _, ok := repo.(runpkg.StageCASTransitioner); ok {
		return nil
	}
	return fmt.Errorf("run repository %T does not implement run.StageCASTransitioner; the reap-failure path "+
		"(POST /v0/runs/{run_id}/stages/{stage_id}/reap-failure) would refuse every report at runtime rather than "+
		"degrade to run.FailStage, which can fail a live park. Wire a CAS-capable run repository", repo)
}

// newAuditRepository builds the audit repository the server is wired with: the
// concrete Postgres repository wrapped by the decision-index decorator (E75.2 /
// #3730, ADR-082), which projects every decision-bearing append into
// decision_index best-effort — an index failure is logged and swallowed, never
// failing the decision. This is the SINGLE construction point, so every live
// decision reaches the index; anything appended through a repository built
// elsewhere is reconstructed by `fishhawkd decision-index backfill`.
//
// The decorator forwards every optional audit capability server/*.go
// type-asserts (AnchoredChainAppender, DedupedChainAppender,
// GroomingWindowAppender, RetryBudgetAppender). NewIndexingRepository refuses an
// inner repository lacking one, and that refusal is RETURNED so runServe logs it
// and exits rather than boot a server whose capability assertions silently fail.
func newAuditRepository(pool *pgxpool.Pool, logger *slog.Logger) (audit.Repository, error) {
	repo, err := decisionindex.NewIndexingRepository(
		audit.NewPostgresRepository(pool),
		decisionindex.NewStore(pool),
		decisionindex.NewPoolResolver(pool),
		logger,
	)
	if err != nil {
		return nil, err
	}
	return repo, nil
}

// dispatchWatchdogCapabilityError is the boot-time refusal for a run repository
// that cannot supply the dispatch-liveness signal the watchdog measures its
// deadline from (#2744). It is a STARTUP check, gated on
// --enable-dispatch-watchdog, never per-request; runServe calls it exactly once,
// after every decorator has been applied to cfg.RunRepo.
//
//   - A repo implementing runpkg.DispatchLivenessLister returns nil — the
//     POSITIVE path (production postgresRepo always does, guaranteed by the
//     compile-time assertion in run/dispatchliveness.go). A capability-carrying
//     RunRepo boots even when wrapped, as long as the wrapper forwards the
//     capability.
//   - Any other repo — nil (a DB-less boot) or a non-Postgres one lacking the
//     capability — returns an error naming the missing interface: the watchdog's
//     only fallback would be the heartbeat-defeatable Stage.UpdatedAt signal
//     #2744 removes, so this cell refuses to boot rather than run a defeatable or
//     never-firing watchdog.
//
// The error is RETURNED (not logged here) so the runServe call site is the single
// distinctive point that logs the refusal and returns exitFailure, mirroring the
// #2107 / #2672 convention. Extracting the type-assertion out of the inline call
// site makes the POSITIVE path unit-testable without a live database (a pool-free
// runpkg.NewPostgresRepository(nil) carries the capability), which the runServe
// negative-path test alone cannot cover.
func dispatchWatchdogCapabilityError(repo runpkg.Repository) error {
	if _, ok := repo.(runpkg.DispatchLivenessLister); ok {
		return nil
	}
	return fmt.Errorf("--enable-dispatch-watchdog set but the configured RunRepo %T does not carry the dispatch-liveness capability (run.DispatchLivenessLister); refusing to start rather than run a heartbeat-defeatable or never-firing watchdog", repo)
}

// regionPinOptions carries the two env values that decide whether this cell
// participates in regional handoffs (ADR-062, E44.7 / #1831).
type regionPinOptions struct {
	homeRegion    string
	handoffSecret string
}

// resolveRegionPin returns the (server.Config.HandoffSecret,
// server.Config.RegionPinner) pair for this deployment.
//
// The surface is constructed ONLY when all three inputs are present: the cell's
// own region, the shared handoff secret, and an account query surface (i.e. a
// configured database). Any one missing returns ("", nil) — the DISABLED
// posture, in which server.withRegionPin refuses a routed request carrying a
// handoff with 503 rather than serving it as though the handoff were absent.
// Disabling is logged once at startup naming what is missing, because a cell
// that silently declines to pin is indistinguishable from a healthy one until
// an account lands in the wrong region.
//
// Returning "" for the secret even when a secret WAS supplied is deliberate:
// half-configured is not a distinct posture, and carrying the secret into a
// Config with no pinner would make the fail-closed guard depend on two
// conditions instead of one.
func resolveRegionPin(opts regionPinOptions, q account.RegionPinnerQueries, logger *slog.Logger) (string, *account.RegionPinner) {
	var missing []string
	if opts.homeRegion == "" {
		missing = append(missing, "FISHHAWKD_HOME_REGION")
	}
	if opts.handoffSecret == "" {
		missing = append(missing, "FISHHAWKD_HANDOFF_SECRET")
	}
	if q == nil {
		missing = append(missing, "FISHHAWKD_DATABASE_URL")
	}
	if len(missing) > 0 {
		logger.Info("region-pin surface disabled; a routed request carrying a directory handoff will be refused with 503 (requests without fh_* parameters are unaffected)",
			slog.String("missing", strings.Join(missing, ", ")),
			slog.String("ref", "#1831"))
		return "", nil
	}
	logger.Info("region-pin surface enabled",
		slog.String("home_region", opts.homeRegion),
		slog.String("routed_path", server.RoutedOnboardingPath),
		slog.String("ref", "#1831"))
	return opts.handoffSecret, account.NewRegionPinner(q, opts.homeRegion)
}

// resolveRefinementDrafter builds the E34.2 refinement drafting agent
// (server.RefinementDrafter) from the local-claude reviewer options. It returns
// a *refinement.Drafter over a claudecode client when the local claude adapter
// is configured — binding NO work-management conventions: each Draft call
// takes the session's resolved conventions (ADR-110 / ADR-114, #4626) — and a
// literal nil interface (never a typed-nil) otherwise — so the server's
// nil-Drafter guard degrades ONLY the agent-backed gate arms (create-session,
// brief-amendment) to 503 while GET / direct edit / decision keep working. It
// reuses the local claude binary/model already resolved for the plan reviewer.
func resolveRefinementDrafter(opts planReviewerOptions, logger *slog.Logger) server.RefinementDrafter {
	if !opts.enableLocalClaudeReviewer {
		return nil
	}
	client := claudecode.NewClient(claudecode.Config{
		Binary: opts.localClaudeBinary,
		Model:  opts.localClaudeModel,
	})
	logger.Info("refinement drafting agent configured",
		slog.String("adapter", "claudecode"),
		slog.String("binary", opts.localClaudeBinary),
		slog.String("model", opts.localClaudeModel))
	return refinement.NewDrafter(client)
}

// resolveRefinementRepo builds the always-on Postgres refinement repository
// (E34.2 / #1593) the serve DB block wires into Config.RefinementRepo. Extracted
// as the single construction seam so the serve-wiring test drives the SAME
// production call rather than duplicating refinement.NewPostgresRepository — a
// hand-rolled duplicate would pass even if the DB block stopped populating the
// field.
func resolveRefinementRepo(pool *pgxpool.Pool) refinement.Repository {
	return refinement.NewPostgresRepository(pool)
}

// resolveGitLabClient constructs the gitlab work-item client when BOTH the
// instance base URL and access token are set (ADR-058 Phase 2, #1856),
// mirroring the jira all-or-warn gate. A partial config — exactly one of the
// two set — returns a nil client and partial=true so the caller warns and
// leaves the provider disabled (the endpoint stays 501 for provider: gitlab).
// Both empty returns nil, false (the provider is simply not configured).
// Extracted so the gating is unit-testable without booting the server.
func resolveGitLabClient(baseURL, token string) (client *gitlabclient.Client, partial bool) {
	switch {
	case baseURL != "" && token != "":
		return gitlabclient.New(baseURL, token), false
	case baseURL != "" || token != "":
		return nil, true
	default:
		return nil, false
	}
}

// resolveGitLabForge constructs the gitlab forge.Forge adapter (ADR-058 /
// E45.5, #1859) when BOTH the instance base URL and access token are set,
// mirroring resolveGitLabClient's both-or-neither gate. A partial or empty
// config returns nil so the caller leaves the forge registry without a
// gitlab entry (forge.Get("gitlab") then fails closed with an
// *UnknownForgeError). The adapter is wired with a static-token credential
// provider carrying token — the v0 group/project access-token path; the
// group-scoped OAuth broker is deferred. Extracted so the gating is
// unit-testable without booting the server.
//
// opts thread the per-installation base-URL resolver + host allowlist (E44.16 /
// #2094) onto the underlying gitlabclient.Factory. They are additive: passing a
// nil resolver / empty allowlist (the no-pool posture) leaves every constructed
// client on the deployment-default base, byte-identical to the pre-#2094 forge.
func resolveGitLabForge(baseURL, token string, opts ...forgegitlab.Option) *forgegitlab.Forge {
	if baseURL == "" || token == "" {
		return nil
	}
	return forgegitlab.New(baseURL, forgegitlab.NewStaticCredentialProvider(token), opts...)
}

// installationBaseURLResolver builds the late-bound per-installation base-URL
// hook (E44.16 / #2094) that EVERY per-installation forge consumer shares — the
// GitHub App mint, the githubclient REST client, and the gitlab forge. It
// closes over the forge-neutral account.EndpointResolver and a provider
// discriminator ("github" / "gitlab") and returns that provider's
// installations.forge_base_url for a given installation ref, propagating a real
// resolution fault UNCHANGED so the consuming client FAILS CLOSED (the library
// layer refuses to ship a credential when the hook errors). A NULL column /
// unknown installation resolves to "" — the deployment default, byte-identical
// to Mode 1.
//
// A nil resolver (nil DB pool) returns a nil hook, so the consumer's
// ResolveBaseURL stays nil and its deployment default is untouched. Extracted as
// the single closure factory so the three consumers cannot drift onto different
// resolution logic, and so the resolver→forge_base_url mapping (including the
// fail-closed DB-fault propagation) is unit-testable without booting the server.
//
// Only forge_base_url is consumed. oauth_base_url is deliberately dropped: its
// sole would-be consumer is the OAuth / device-flow LOGIN host, which is
// pre-identification (no installation is known until AFTER the default-host
// login completes), so the per-installation OAuth/identity leg is DEFERRED — see
// resolveIdentityProvider and backend/internal/auth/github_oauth.go.
func installationBaseURLResolver(r *account.EndpointResolver, provider string) func(ctx context.Context, installationRef string) (string, error) {
	if r == nil {
		return nil
	}
	return func(ctx context.Context, installationRef string) (string, error) {
		forgeBase, _, err := r.ResolveInstallationEndpoints(ctx, provider, installationRef)
		return forgeBase, err
	}
}

// webhookStoreNeeded reports whether the shared webhook delivery store
// must be created. The store is shared by the GitHub and GitLab
// receivers (delivery ids are namespaced, E45.6 / #1860), so it is
// needed when EITHER forge's webhook secret is set — a GitLab-only
// deployment needs the store just as a GitHub-only one does. Previously
// the store was gated on the GitHub secret alone. The alert ingress
// (E35.4 / #1601) marks its post-verification nonce
// ("alert:<source>:<mac>") in the same store, so configured alert sources
// need it too: without it a configured ingress would answer a permanent
// 503 alert_store_unconfigured on a deployment with no forge webhook.
func webhookStoreNeeded(githubSecret, gitlabSecret string, alertSourcesConfigured bool) bool {
	return githubSecret != "" || gitlabSecret != "" || alertSourcesConfigured
}

// newWebhookDeliveryStore builds the shared webhook delivery store,
// consulting webhookStoreNeeded so the gating lives in exactly one place:
// the store is created when EITHER forge's secret is set (a GitLab-only
// deployment needs it just as a GitHub-only one does) or alert sources are
// configured (the alert ingress's nonce, E35.4 / #1601), and nil is returned
// when none is — so runServe's call site cannot re-inline a GitHub-only
// gate while leaving webhookStoreNeeded intact (E45.6 binding condition 2 /
// fix-up). Prefers the Postgres-backed store when a pool is available
// (dedup survives restarts, shared across instances) and falls back to an
// in-memory store otherwise. The second return is the concrete
// *webhook.PostgresStore for the evictor wiring — non-nil only on the
// Postgres path, nil for the memory store and the no-store case.
func newWebhookDeliveryStore(pool *pgxpool.Pool, githubSecret, gitlabSecret string, alertSourcesConfigured bool, retention time.Duration) (webhook.DeliveryStore, *webhook.PostgresStore) {
	if !webhookStoreNeeded(githubSecret, gitlabSecret, alertSourcesConfigured) {
		return nil, nil
	}
	if pool != nil {
		pg := webhook.NewPostgresStore(pool)
		return pg, pg
	}
	return webhook.NewMemoryStore(retention), nil
}

// loadConventionsOverride reads and parses the deployment-level
// work-management conventions file at path (FISHHAWKD_WORKMGMT_CONVENTIONS),
// returning the BREAK-GLASS fallback the per-repo conventions loader (#2022)
// serves when its discriminator-driven resolution falls through (ADR-058
// Phase 2, #1856). An empty path returns a nil func and nil error (no
// override — the loader falls to workmgmt.Default()). A read or parse
// failure returns a precise error naming the path + cause so runServe fails
// startup fast rather than serving a half-configured provider. Extracted so
// the read/parse/fail-fast branches are unit-testable without booting the
// server.
func loadConventionsOverride(path string) (func() (workmgmt.Conventions, bool), error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read work-management conventions %q: %w", path, err)
	}
	conv, err := workmgmt.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse work-management conventions %q: %w", path, err)
	}
	return func() (workmgmt.Conventions, bool) { return conv, true }, nil
}

// gitlabDeploymentScopeRef is the deployment-level credential-scope ref the
// conventions loader fetches gitlab files under. The E45.5 gitlab forge is
// wired with a static-token credential provider that ignores the ref, so the
// value only needs to be non-zero — a zero scope is the loader's
// "gitlab unconfigured" sentinel.
const gitlabDeploymentScopeRef = "gitlab:deployment"

// registeredFileFetcher resolves id from the forge registry as a
// forge.FileFetcher, or nil when the forge is absent (unconfigured) or does
// not implement the file-read capability — the per-repo conventions loader
// then treats that provider like an unregistered forge and falls through to
// its override/Default chain.
func registeredFileFetcher(id string) forge.FileFetcher {
	f, err := forge.Get(id)
	if err != nil {
		return nil
	}
	ff, ok := f.(forge.FileFetcher)
	if !ok {
		return nil
	}
	return ff
}

// registeredCIRequirementReader resolves id from the forge registry as a
// forge.CIRequirementReader, or nil when the forge is absent (unconfigured)
// or does not implement the merge-requirement read capability (E45.55 /
// #3490). The GitLab dispatcher treats nil as "greenness unknown": the run is
// still minted, with a nil RequiredChecksSnapshot and a WARN.
func registeredCIRequirementReader(id string) forge.CIRequirementReader {
	f, err := forge.Get(id)
	if err != nil {
		return nil
	}
	r, ok := f.(forge.CIRequirementReader)
	if !ok {
		return nil
	}
	return r
}

// documentInjectionForgeIDs is the preference order the repo-document
// injection seam selects a forge in: github first, gitlab as the single-forge
// fallback. Config.DocumentResolver holds ONE Fetcher and ONE commit resolver,
// so a mixed deployment reads every declared document through the SELECTED
// forge. That selection alone does NOT make a non-selected-forge repo fail:
// forge.RepoRef carries only owner/name, so a gitlab-hosted `acme/widgets`
// whose owner/name ALSO names an accessible github repository would resolve,
// and the prompt would carry THAT repository's charter — a cross-repository
// provenance failure, not the refusal the mixed-forge guarantee claims.
// documentForgeOwnershipGuard is what actually enforces it; see there.
// Routing per repo is a change to the shared mechanism
// (backend/internal/repodoc), not to this wiring.
var documentInjectionForgeIDs = []string{"github", "gitlab"}

// serveContext is runServe's shutdown context: cancelled on SIGINT/SIGTERM.
// A seam so a test can drive runServe to a live listener and stop it without
// signalling the test process.
var serveContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// serveOpsMonitorSeams are the ops monitor's probe seams under runServe; the
// zero value is production.
var serveOpsMonitorSeams opsMonitorSeams

// newServer indirects server.New so serve_test can observe the FULLY
// CONSTRUCTED server.Config runServe builds — the seam the cross-layer
// single-tenant-profile-reaches-the-denial-log test (#2468) captures through.
// A zero-branch func var, never a production nil check; runServe calls it
// exactly where it called server.New.
var newServer = server.New

// forgeGetter is the registry read the document-injection wiring performs.
// Injected rather than called directly so serve_test.go can assert the
// preference order without mutating the process-wide forge registry.
type forgeGetter func(id string) (forge.Forge, error)

// repositoryGetter is the narrow view of forge.Forge the base-ref adapter
// needs.
type repositoryGetter interface {
	GetRepository(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef) (*forge.Repository, error)
}

// documentForge is one registered forge that can read files.
type documentForge struct {
	id      string
	forge   forge.Forge
	fetcher forge.FileFetcher
}

// fileCapableForges returns every registered forge that can read files, in
// documentInjectionForgeIDs preference order. The LENGTH is load-bearing, not
// just the head: a deployment with more than one file-capable forge is MIXED,
// and an owner/name that resolves to no known provider is genuinely ambiguous
// there (see documentForgeOwnershipGuard).
func fileCapableForges(get forgeGetter) []documentForge {
	if get == nil {
		return nil
	}
	var out []documentForge
	for _, id := range documentInjectionForgeIDs {
		f, err := get(id)
		if err != nil || f == nil {
			continue
		}
		ff, ok := f.(forge.FileFetcher)
		if !ok {
			continue
		}
		out = append(out, documentForge{id: id, forge: f, fetcher: ff})
	}
	return out
}

// selectDocumentForge returns the first registered forge that can read files,
// in documentInjectionForgeIDs order, or ("", nil, nil) when none can.
func selectDocumentForge(get forgeGetter) (forge.Forge, forge.FileFetcher, string) {
	candidates := fileCapableForges(get)
	if len(candidates) == 0 {
		return nil, nil, ""
	}
	return candidates[0].forge, candidates[0].fetcher, candidates[0].id
}

// documentForgeOwnershipGuard wraps the document credential-scope resolver so a
// repo that does NOT live on the selected forge can never resolve through it.
//
// This is the cross-repository provenance control. The whole document read —
// credential scope, default-branch lookup (documentBaseRefResolver calls this
// same func) and the file fetch (resolveInjectedDocuments resolves the scope
// before every repodoc.Resolve) — funnels through the scope resolver, so a
// refusal here refuses all three with ZERO forge calls. Without it a gitlab
// run whose owner/name also names an accessible github repository injects THAT
// repository's charter: a wrong document served as if it were the repo's own,
// which is worse than the refusal the mixed-forge guarantee promises.
//
// The provider discriminator is the same accounts.provider lookup the
// conventions loader (E45.16 / #2022) and the repo-visibility cross-forge deny
// (#2071) consult, and the posture is deliberately aligned with them:
//
//   - provider RESOLVED and it is not the selected forge → REFUSE. This is the
//     collision case, and it is refused whether or not the deployment is mixed.
//   - resolver ERROR → REFUSE. A transient DB fault must never silently select
//     a different provider's repository.
//   - AMBIGUOUS (no resolver wired, or found=false: owner unregistered, or
//     registered under both providers) → refuse only on a MIXED deployment,
//     where a second forge genuinely could own the repo. On a single-forge
//     deployment there is no other forge to confuse it with and no accounts
//     row is required to read a document, so this stays exactly the
//     pre-guard posture rather than switching document injection off for every
//     deployment without an accounts table.
func documentForgeOwnershipGuard(
	selectedID string,
	mixed bool,
	providers server.ProviderResolver,
	inner func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error),
) func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error) {
	return func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error) {
		if providers != nil {
			provider, found, err := providers.ResolveProvider(ctx, repo.String())
			if err != nil {
				return forge.CredentialScope{}, fmt.Errorf("resolve the forge that owns %s before reading a declared "+
					"document through %s: %w", repo, selectedID, err)
			}
			if found {
				if provider != selectedID {
					return forge.CredentialScope{}, fmt.Errorf("refusing to read a declared document for %s through "+
						"the %s forge: that repository is registered on %s, and owner/name alone does not identify a "+
						"repository across forges — reading it through %s could return a DIFFERENT repository's "+
						"document", repo, selectedID, provider, selectedID)
				}
				return inner(ctx, repo)
			}
		}
		if mixed {
			return forge.CredentialScope{}, fmt.Errorf("refusing to read a declared document for %s through the %s "+
				"forge: this deployment has more than one forge that can read files and no accounts row identifies "+
				"which one owns %s, so owner/name could name a different repository on the other forge. Register the "+
				"repository owner under its provider (accounts.provider) so the document read is attributable",
				repo, selectedID, repo)
		}
		return inner(ctx, repo)
	}
}

// documentBaseRefResolver adapts a forge into Config.DocumentBaseRef: the ref
// a declared document is pinned AGAINST is the repo's DEFAULT BRANCH, which
// repodoc then pins to a 40-hex commit before any fetch (repodoc.pinCommit
// refuses anything else). It REFUSES an empty default branch rather than
// returning it: forge.FileFetcher reads an empty ref as the repo's default
// branch — the mutable read pinning exists to prevent.
//
// Why the default branch and not a per-run base: a backlog-grooming run
// produces no diff and owns no branch, so there is no per-run base to resolve
// and the trunk IS the base. Code-change runs get their per-run source from
// this same adapter, called ONCE at run admission instead of at serve time:
// Server.captureDocumentBaseCommit pins the head it returns and stamps it on
// runs.document_base_commit (E55.7 / #3746), and a declaration marked
// repodoc.BaseSourceRunAdmission is resolved only at that recorded commit —
// see backend/internal/repodoc/README.md.
func documentBaseRefResolver(repos repositoryGetter,
	scope func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error),
) func(ctx context.Context, repo forge.RepoRef) (string, error) {
	return func(ctx context.Context, repo forge.RepoRef) (string, error) {
		var cs forge.CredentialScope
		if scope != nil {
			var err error
			cs, err = scope(ctx, repo)
			if err != nil {
				return "", fmt.Errorf("resolve credential scope for %s: %w", repo, err)
			}
		}
		meta, err := repos.GetRepository(ctx, cs, repo)
		if err != nil {
			return "", fmt.Errorf("resolve default branch for %s: %w", repo, err)
		}
		if meta == nil || strings.TrimSpace(meta.DefaultBranch) == "" {
			return "", fmt.Errorf("forge reported no default branch for %s: a declared document must be pinned "+
				"against an explicit ref, and an empty ref is a mutable read", repo)
		}
		return meta.DefaultBranch, nil
	}
}

// wireDocumentInjection installs the FOUR repo-document injection Config
// members — resolver, credential scope, base ref, declarations — TOGETHER, or
// leaves all four nil. It returns the selected forge id, or "" when injection
// stays inert.
//
// ALL FOUR OR NONE is load-bearing, not tidiness:
// Server.resolveInjectedDocuments treats a CONFIGURED DocumentDeclarations
// with a nil DocumentResolver as a wiring defect and fails EVERY prompt
// request, not just grooming ones. A no-forge deployment must therefore leave
// the whole seam nil — which is safe because the charter's layer-2 check
// (Server.assertCharterInjected) refuses a backlog-grooming prompt
// independently of the seam.
//
// It is called BEFORE server.New because server.New COPIES its Config by
// value: a post-New assignment to cfg would never reach the constructed
// Server. The Server-dependent members are supplied as closures the caller
// binds to the srv variable server.New assigns (approval condition H3).
//
// The installed DocumentScope is wrapped by documentForgeOwnershipGuard, so a
// repository that does not live on the selected forge is REFUSED rather than
// read through it — the mixed-deployment cross-repository failure owner/name
// alone cannot exclude.
func wireDocumentInjection(
	cfg *server.Config,
	get forgeGetter,
	githubScope func(ctx context.Context, owner, name string) (forge.CredentialScope, error),
	declarations func(ctx context.Context, runRow *runpkg.Run, stage *runpkg.Stage) ([]repodoc.Declaration, string, error),
) string {
	candidates := fileCapableForges(get)
	if len(candidates) == 0 || declarations == nil {
		return ""
	}
	f, ff, id := candidates[0].forge, candidates[0].fetcher, candidates[0].id
	var scope func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error)
	if id == "github" {
		if githubScope == nil {
			return ""
		}
		scope = func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error) {
			return githubScope(ctx, repo.Owner, repo.Name)
		}
	} else {
		static := forge.FromRef(gitlabDeploymentScopeRef)
		scope = func(context.Context, forge.RepoRef) (forge.CredentialScope, error) { return static, nil }
	}
	// Cross-forge ownership guard, applied BEFORE the scope is handed to
	// either consumer so the base-ref lookup and the file fetch are both
	// covered. cfg.RepoProviders is already wired above (it needs only the
	// pool), which is why this reads it off cfg rather than taking a
	// parameter.
	scope = documentForgeOwnershipGuard(id, len(candidates) > 1, cfg.RepoProviders, scope)
	// forge.Forge declares GetBranchSHA, so the selected forge satisfies
	// repodoc's commit-resolver view directly — repodoc pins the default
	// branch to a commit itself.
	cfg.DocumentResolver = &repodoc.Resolver{Fetcher: ff, Commits: f}
	cfg.DocumentScope = scope
	cfg.DocumentBaseRef = documentBaseRefResolver(f, scope)
	cfg.DocumentDeclarations = declarations
	return id
}

// buildRepoConventionsLoader assembles the per-repo work-management
// conventions loader (E45.16 / #2022) from the registered forges (each
// guarded — an absent forge yields a nil fetcher and that provider falls
// through to override/Default), the server's GitHub repo-scope resolution,
// the deployment gitlab scope, the accounts provider discriminator, and the
// break-glass override, plus the administrator-controlled destination
// allow-list (E44.14 / #2090). Extracted so serve_test.go can assert the
// wiring (loader installed, override as fallback, allow-list threaded)
// without booting the server.
func buildRepoConventionsLoader(srv *server.Server, resolver server.ProviderResolver, override func() (workmgmt.Conventions, bool), allowedDestinations server.DestinationAllowList) *server.RepoConventionsLoader {
	gitlabFetcher := registeredFileFetcher("gitlab")
	var gitlabScope forge.CredentialScope
	if gitlabFetcher != nil {
		gitlabScope = forge.FromRef(gitlabDeploymentScopeRef)
	}
	return server.NewRepoConventionsLoader(server.RepoConventionsLoaderConfig{
		Resolver:      resolver,
		GitHubFetcher: registeredFileFetcher("github"),
		GitLabFetcher: gitlabFetcher,
		GitHubScope:   srv.GitHubRepoScopeResolver(),
		GitLabScope:   gitlabScope,
		Override:      override,
		// Deployment-controlled exceptions to the destination binding
		// (E44.14 / #2090); nil means strict binding.
		AllowedDestinations: allowedDestinations,
	})
}

// resolveIdentityProvider is the OAuth-config gate for the forge-neutral
// identity provider (E39.1 / #1706): with an OAuth client_id present it
// constructs the GitHub device-flow + REST implementation; absent it
// returns nil so server.New falls back to the deny-by-default NoOp. token
// is the optional REST-read accessor (nil → anonymous reads). Extracted so
// the config-gated wiring seam is unit-testable without booting the server.
//
// oauthClientSecret is ALWAYS threaded (identity.WithClientSecret): the
// token-login mint's client binding (#4627) authenticates GitHub's
// check-a-token call with the client's own id + secret, and a provider
// without it refuses every VerifyAccessToken with
// ErrClientCredentialUnconfigured (503) rather than falling back to
// owner-only verification.
func resolveIdentityProvider(oauthClientID, oauthClientSecret string, token func(context.Context) (string, error), apiBaseURL, oauthBaseURL string) identity.IdentityProvider {
	if oauthClientID == "" {
		return nil
	}
	opts := []identity.Option{identity.WithClientSecret(oauthClientSecret)}
	// Only override when the deployment configured a non-default endpoint
	// (E44.2 / #1826). Empty values leave the GitHub hosts untouched, so an
	// unconfigured deployment constructs exactly as before.
	if apiBaseURL != "" || oauthBaseURL != "" {
		opts = append(opts, identity.WithBaseURLs(apiBaseURL, oauthBaseURL))
	}
	return identity.NewGitHubIdentityProvider(oauthClientID, token, opts...)
}

// resolveGitLabIdentityProvider is the BOTH-OR-NEITHER config gate for the
// GitLab federated identity provider (E66.4 / #2392), mirroring
// resolveIdentityProvider's extract-the-gate-so-it-is-unit-testable shape
// and resolveGitLabClient's both-or-neither posture.
//
// It needs the instance base URL (the device endpoints and /api/v4 both hang
// off it, and GitLab may be SaaS or any self-managed host) AND the
// NON-Confidential device application's client_id. With either missing there
// is no drivable device flow, so it returns nil and no gitlab entry is
// advertised. There is NO fallback from the device client id to the
// Confidential browser-leg client id (binding constraint 7): a Confidential
// application cannot serve the client_id-only device grant, so falling back
// would advertise an id the CLI cannot use.
//
// token is the optional deployment-credential accessor for the members reads
// (nil → anonymous, the stated fail-closed degrade). It returns the INTERFACE
// and an untyped nil for the same reason resolveRepoVisibility does: a typed
// nil would be a non-nil interface whose every call fails.
func resolveGitLabIdentityProvider(baseURL, deviceClientID string, token func(context.Context) (string, error)) identity.IdentityProvider {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(deviceClientID) == "" {
		return nil
	}
	return identity.NewGitLabIdentityProvider(baseURL, deviceClientID, token)
}

// gitlabIdentityWarnings returns the boot warnings for the GitLab federated
// identity leg (E66.4 / #2392). Extracted as a pure decision so both
// asymmetric half-configurations are assertable without booting a server —
// a WARN that silently stopped firing is exactly the operator-facing
// regression an inline log line makes untestable.
//
// Two independent conditions, each its own warning:
//   - a configured device leg with NO FISHHAWKD_GITLAB_TOKEN: the members
//     reads go anonymous, and GitLab answers an unauthenticated read on a
//     private project's members endpoint 404, so the mint's permission gate
//     denies every user. Fail-closed, but non-functional for the common
//     private-repo case.
//   - a base URL with NO device client id: the device flow stays
//     unconfigured. The Confidential browser-leg client id is deliberately
//     NOT a fallback (binding constraint 7), so this state is silent
//     otherwise.
func gitlabIdentityWarnings(baseURL, deviceClientID, deploymentToken string) []string {
	var warnings []string
	if strings.TrimSpace(baseURL) != "" && strings.TrimSpace(deviceClientID) != "" && strings.TrimSpace(deploymentToken) == "" {
		warnings = append(warnings, "gitlab identity-provider REST reads stay anonymous: FISHHAWKD_GITLAB_TOKEN is not set, so the token-mint authz gate (fishhawk token login --provider gitlab) will deny every user on a private operator repo (GitLab answers an unauthenticated members read 404)")
	}
	if strings.TrimSpace(baseURL) != "" && strings.TrimSpace(deviceClientID) == "" {
		warnings = append(warnings, "gitlab device flow unconfigured: FISHHAWKD_GITLAB_BASE_URL is set but FISHHAWKD_GITLAB_DEVICE_CLIENT_ID is not; register a NON-Confidential GitLab application for the device flow (FISHHAWKD_GITLAB_OAUTH_CLIENT_ID is the Confidential browser-sign-in application and is deliberately NOT used as a fallback)")
	}
	return warnings
}

// Environment knobs of the E75.5 / #3733 divergence threshold.
const (
	envDivergenceEnabled      = "FISHHAWKD_PRECEDENT_DIVERGENCE_ENABLED"
	envDivergenceMinDecisions = "FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_DECISIONS"
	envDivergenceMinAgreement = "FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_AGREEMENT"
	envDivergenceWindow       = "FISHHAWKD_PRECEDENT_DIVERGENCE_WINDOW"
	envDivergenceClasses      = "FISHHAWKD_PRECEDENT_DIVERGENCE_CLASSES"
)

// divergenceConfigFromEnv builds server.Config.DivergenceConfig from the
// FISHHAWKD_PRECEDENT_DIVERGENCE_* knobs. It returns NIL — the disabled,
// byte-identical-to-today posture — unless _ENABLED parses true. Every knob is
// parsed STRICTLY whether or not the feature is enabled, and any malformed
// value (an unparseable bool/int/float/window, an out-of-range threshold, a
// class outside the closed allow-list) is an error naming the variable, so a
// typo never silently becomes a default nobody chose. Unset numeric knobs take
// precedent.DefaultDivergenceConfig()'s placeholders.
func divergenceConfigFromEnv(getenv func(string) string) (*precedent.DivergenceConfig, error) {
	def := precedent.DefaultDivergenceConfig()
	enabled := false
	if v := strings.TrimSpace(getenv(envDivergenceEnabled)); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q is not a boolean", envDivergenceEnabled, v)
		}
		enabled = b
	}
	minDecisions := def.MinDecisions
	if v := strings.TrimSpace(getenv(envDivergenceMinDecisions)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q is not an integer", envDivergenceMinDecisions, v)
		}
		minDecisions = n
	}
	minAgreement := def.MinAgreement
	if v := strings.TrimSpace(getenv(envDivergenceMinAgreement)); v != "" {
		x, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil, fmt.Errorf("%s=%q is not a number", envDivergenceMinAgreement, v)
		}
		minAgreement = x
	}
	window := def.Window
	if v := strings.TrimSpace(getenv(envDivergenceWindow)); v != "" {
		w, err := precedent.ParseWindow(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", envDivergenceWindow, err)
		}
		window = w
	}
	var classes []string
	if v := strings.TrimSpace(getenv(envDivergenceClasses)); v != "" {
		classes = strings.Split(v, ",")
	}
	cfg, err := precedent.NewDivergenceConfig(enabled, minDecisions, minAgreement, window, classes)
	if err != nil {
		return nil, fmt.Errorf("FISHHAWKD_PRECEDENT_DIVERGENCE_*: %w", err)
	}
	if !cfg.Enabled {
		return nil, nil
	}
	return &cfg, nil
}

// validateIssueSetResolutionBudget is the startup gate on
// --issue-set-resolution-budget / FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET
// (E54.59 / #3113), extracted for the same reason resolveMCPRouteMode is: the
// refusal IS the behavior, and it must be assertable without booting a server.
//
// Zero means "use server.DefaultIssueSetResolutionBudget" and is accepted. A
// NEGATIVE value is a typo that would otherwise silently take the default. A
// value ABOVE server.MaxIssueSetResolutionBudget is refused naming BOTH the
// configured value and the permitted maximum, because the maximum is a
// cross-process invariant: the MCP client's issue-set timeout sits above it so
// the client can never be what gives up first. server.issueSetResolutionBudget
// clamps at the read site regardless — this refusal exists so an operator who
// asked for more is told rather than silently clamped.
func validateIssueSetResolutionBudget(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("--issue-set-resolution-budget must not be negative; got %s (0 or unset uses the %s default)",
			d, server.DefaultIssueSetResolutionBudget)
	}
	if d > server.MaxIssueSetResolutionBudget {
		return fmt.Errorf("--issue-set-resolution-budget %s exceeds the permitted maximum %s; the maximum is what the MCP client's issue-set request timeout is set above, so a larger budget would let the client give up before the server does",
			d, server.MaxIssueSetResolutionBudget)
	}
	return nil
}

// resolveDefaultHostCapacity is the startup gate on --default-host-capacity /
// FISHHAWKD_DEFAULT_HOST_CAPACITY (ADR-094 Amendment A5 item 2(b)), extracted
// for the same reason validateIssueSetResolutionBudget is: the refusal IS the
// behavior, and it must be assertable without booting a server.
//
// Empty or whitespace-only means unset and returns 0; the server's ladder then
// falls to concurrency.DefaultHostCapacity. A trimmed integer in
// 1..concurrency.MaxLimit is accepted. Anything else (0, negative, above the
// maximum, a fraction or a non-number) is refused naming the flag, the
// environment variable, the value and the permitted range: A5 requires an
// invalid set value to refuse start-up rather than silently size every host
// at 3.
func resolveDefaultHostCapacity(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 1 || n > concurrency.MaxLimit {
		return 0, fmt.Errorf("--default-host-capacity / FISHHAWKD_DEFAULT_HOST_CAPACITY must be an integer in 1..%d; got %q (unset uses %d)",
			concurrency.MaxLimit, raw, concurrency.DefaultHostCapacity)
	}
	return n, nil
}

// resolveDefaultHostImplementLimit is the startup gate on
// --default-host-implement-limit / FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT
// (ADR-154 D2), with the same contract as resolveDefaultHostCapacity: the
// refusal IS the behavior, and it must be assertable without booting a server.
//
// Empty or whitespace-only means unset and returns 0; an undeclared host then
// keeps the workflow's spec value for local-implement:<host>. A trimmed
// integer in 1..concurrency.MaxLimit is accepted. Anything else (0, negative,
// above the maximum, a fraction or a non-number) is refused naming the flag,
// the environment variable, the value and the permitted range, rather than
// silently leaving the host uncapped.
func resolveDefaultHostImplementLimit(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 1 || n > concurrency.MaxLimit {
		return 0, fmt.Errorf("--default-host-implement-limit / FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT must be an integer in 1..%d; got %q (unset sets no host fallback: the workflow's spec value governs local-implement:<host>)",
			concurrency.MaxLimit, raw)
	}
	return n, nil
}

// resolveDefaultHostGroupLimits is the startup gate on the repeatable
// --default-host-group-limit <name>=<n> and FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS
// (a comma-separated <name>=<n> list), ADR-094 Amendment A6 item 2(b),
// extracted so the refusal is assertable without booting a server.
//
// An unset, empty or whitespace-only environment variable contributes no
// entries. Otherwise the environment's entries and then the flags' entries
// form ONE list for hostdispatcher.ParseHostGroupLimitList (ADR-104 A4 item
// 1's entry rules), so a name given in both is a duplicate. No entries at all
// returns (nil, nil): the server's ladder then falls to the built-in 1. Any
// invalid entry is refused naming the flag, the environment variable, the
// entry and the 1..64 range, so start-up never silently sizes a host group at
// 1 when an operator asked for more.
func resolveDefaultHostGroupLimits(env string, flags []string) (map[string]int, error) {
	var entries []string
	if strings.TrimSpace(env) != "" {
		entries = append(entries, strings.Split(env, ",")...)
	}
	entries = append(entries, flags...)
	limits, err := hostdispatcher.ParseHostGroupLimitList(entries)
	if err != nil {
		return nil, fmt.Errorf("--default-host-group-limit / FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS: %w (each entry is <name>=<n> with n in %d..%d, at most %d entries; capacity and implement are reserved)",
			err, hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit, hostdispatcher.MaxHostGroupLimits)
	}
	return limits, nil
}

// resolveRepoVisibility is the BOTH-REQUIRED config gate for the per-identity
// repo-ACL mirror (ADR-057 Amendment A2, E44.10 / #2071), extracted from the
// wiring for the same reason resolveIdentityProvider is: the gate is the
// behavior, and it must be assertable without booting a server.
//
// The mirror needs a store (a database) AND a forge permission resolver (a
// configured IdentityProvider). With either missing there is nothing to
// resolve permissions against, so this returns nil and server.Config's
// RepoVisibility stays nil — the untenanted-allow posture, which is EXACTLY
// the pre-#2071 read surface. That is deliberately not a deny: a
// no-database or no-OAuth deployment must keep working unchanged.
//
// It returns the INTERFACE, and returns an untyped nil, on purpose. Handing
// back a typed (*repoacl.Mirror)(nil) would produce a non-nil interface whose
// every call reports ErrNotConfigured, and the server maps a mirror error to
// 503 — so the "unwired" posture would become a 503 on every read instead of
// the intended passthrough. Returning the interface makes that unrepresentable.
//
// ttl is passed through to NewMirror, which substitutes DefaultTTL for any
// non-positive value.
func resolveRepoVisibility(store repoacl.Store, resolver repoacl.PermissionResolver, ttl time.Duration, logger *slog.Logger) server.RepoVisibility {
	if store == nil || resolver == nil {
		return nil
	}
	return repoacl.NewMirror(store, resolver, ttl, logger)
}

// githubEndpoints holds the per-client base-URL overrides derived from the
// FISHHAWKD_GITHUB_* / FISHHAWKD_OAUTH_* endpoint config (E44.2 / #1826). An
// empty field means "unset" — each GitHub client keeps its github.com /
// api.github.com default at use time. This is the Mode 1 (per-deployment)
// realization; Mode 2 (per-installation) rides githubapp.Client.ResolveBaseURL.
type githubEndpoints struct {
	APIBaseURL       string            // githubapp.Client.BaseURL + githubclient.Client.BaseURL
	UploadBaseURL    string            // githubclient.Client.UploadBaseURL
	OAuth            authpkg.OAuthURLs // authpkg.NewGitHubOAuth urls
	IdentityAPIURL   string            // identity REST base (WithBaseURLs apiBase)
	IdentityOAuthURL string            // identity device-flow / OAuth host (WithBaseURLs oauthBase)
}

// resolveGitHubEndpoints maps the raw FISHHAWKD_* endpoint env strings onto the
// per-client override surfaces. It is pure (no I/O, no globals) so serve_test.go
// can pin both the unset-defaults and configured-hosts paths without booting the
// server. The identity provider's device-flow / OAuth host is derived from the
// scheme+host of the OAuth authorize URL (…/login/oauth/authorize lives on the
// same host as the device-code + token endpoints); an unset or unparseable
// authorize URL leaves it empty so the identity provider keeps github.com.
func resolveGitHubEndpoints(apiURL, uploadURL, authorizeURL, tokenURL, userURL, orgsURL string) githubEndpoints {
	ep := githubEndpoints{
		APIBaseURL:    apiURL,
		UploadBaseURL: uploadURL,
		OAuth: authpkg.OAuthURLs{
			AuthorizeURL: authorizeURL,
			TokenURL:     tokenURL,
			UserURL:      userURL,
			OrgsURL:      orgsURL,
		},
		IdentityAPIURL: apiURL,
	}
	if authorizeURL != "" {
		if u, err := url.Parse(authorizeURL); err == nil && u.Scheme != "" && u.Host != "" {
			ep.IdentityOAuthURL = u.Scheme + "://" + u.Host
		}
	}
	return ep
}

// resolveMembershipListers builds the provider-keyed lister map the E44.8
// membership resolver dispatches on. github is registered whenever OAuth is
// configured (the GitHubOAuth client doubles as the org-membership lister);
// gitlab registers ONLY when a base URL is configured, and deliberately needs
// no token — the login gate reads groups with the signing-in USER's OAuth
// access token, never the deployment's FISHHAWKD_GITLAB_TOKEN (which gates the
// separate forge / work-item provider). A provider absent from the map denies,
// so an unconfigured forge can never admit.
//
// Pure (no I/O, no globals) so serve_test.go pins the registration matrix
// without booting the server. The nil check on the concrete lister matters: a
// typed-nil pointer stored in the interface map would read as "registered".
func resolveMembershipListers(githubOAuth *authpkg.GitHubOAuth, gitlabBaseURL string) map[string]authpkg.ForgeMembershipLister {
	listers := map[string]authpkg.ForgeMembershipLister{}
	if githubOAuth != nil {
		listers["github"] = githubOAuth
	}
	if gl := authpkg.NewGitLabMembershipLister(gitlabBaseURL); gl != nil {
		listers["gitlab"] = gl
	}
	return listers
}

// resolveGitLabOAuth builds the GitLab browser sign-in OAuth client (E44.22 /
// #2109) from the per-deployment credential trio, or returns an error when the
// trio is partially configured — the all-three-or-error contract the GitHub
// OAuth leg uses. Returns (nil, nil) when NONE of the three is set (the
// feature-off posture). The endpoint host is the shared
// FISHHAWKD_GITLAB_BASE_URL (the same base the login-gate group lister uses);
// when OAuth creds ARE present but the base URL is empty there is no host to
// reach, so that is a misconfiguration and errors rather than building a client
// against a bare "/oauth/authorize". Pure (no I/O, no globals) so serve_test.go
// can pin both the validation branches and the constructed-client path without
// booting the server.
func resolveGitLabOAuth(baseURL, clientID, clientSecret, callbackURL string) (*authpkg.GitLabOAuth, error) {
	if clientID == "" && clientSecret == "" && callbackURL == "" {
		return nil, nil
	}
	if clientID == "" || clientSecret == "" || callbackURL == "" {
		return nil, errors.New("gitlab oauth misconfigured: --gitlab-oauth-client-id, --gitlab-oauth-client-secret, --gitlab-oauth-callback-url must all be set")
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, errors.New("gitlab oauth misconfigured: FISHHAWKD_GITLAB_BASE_URL must name the GitLab instance host for the browser sign-in flow")
	}
	return authpkg.NewGitLabOAuth(baseURL, clientID, clientSecret, callbackURL, authpkg.GitLabOAuthURLs{}), nil
}

// sortedKeys returns a map's keys in a stable order for logging.
func sortedKeys(m map[string]authpkg.ForgeMembershipLister) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// resolveOperatorRepoToken builds the REST-read token accessor the forge-neutral
// identity provider uses to authenticate its permission/membership reads
// (E39.10 / #1753). The token-mint authz gate (#1708/#1709) reads
// GET /repos/{owner}/{repo}/collaborators/{login}/permission, which GitHub only
// answers for an authenticated caller with push access — so an anonymous read
// 401s and the mint handler 500s. This accessor mints/reuses the operator-repo
// installation token so those reads carry a credential.
//
// It fail-closes to nil (→ anonymous reads, preserving the pre-#1753 behavior)
// when App auth is absent (gh or tokens nil) or operatorRepo is empty / not
// "owner/name". Otherwise it returns a closure that resolves the App
// installation id for the operator repo (an App-JWT endpoint the NewWithSigner
// client already backs) then mints/reuses the per-installation token via the
// CachedProvider.
//
// Like resolveRefinementRepo / resolveIdentityProvider, this is the single
// construction seam the serve-wiring test (TestResolveOperatorRepoToken) drives,
// so a nil hand-off at the OAuth block is caught by a unit test rather than only
// surfacing as a live 500.
func resolveOperatorRepoToken(gh *githubclient.Client, tokens githubapp.TokenProvider, operatorRepo string) func(context.Context) (string, error) {
	if gh == nil || tokens == nil {
		return nil
	}
	owner, name, ok := strings.Cut(operatorRepo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return nil
	}
	repo := forge.RepoRef{Owner: owner, Name: name}
	return func(ctx context.Context) (string, error) {
		installationID, err := gh.GetRepoInstallation(ctx, repo)
		if err != nil {
			return "", fmt.Errorf("resolve operator repo installation: %w", err)
		}
		return tokens.Token(ctx, installationID)
	}
}

// buildModelProviders builds the provider→Fetcher map the live ModelOracle
// (#1341) refreshes. A provider is registered ONLY when its API key is present:
// an absent key leaves the provider UNREGISTERED, so its Snapshot reports
// ok=false and the #1339 validation fails open for it — never a boot blocker.
// Keyed under the EXISTING provider strings "claudecode"/"codex" (the same keys
// the allow-list and #1339's providerForExecutorAgent use), each fetching its
// vendor internally (claudecode→Anthropic, codex→OpenAI). The optional httpClient
// is injected by tests; production passes none so each Fetcher builds its own
// bounded-timeout client.
func buildModelProviders(anthropicKey, openaiKey string, httpClient ...*http.Client) map[string]modeloracle.Fetcher {
	var client *http.Client
	if len(httpClient) > 0 {
		client = httpClient[0]
	}
	providers := make(map[string]modeloracle.Fetcher)
	if anthropicKey != "" {
		providers["claudecode"] = modeloracle.NewAnthropicFetcher(anthropicKey, "", client)
	}
	if openaiKey != "" {
		providers["codex"] = modeloracle.NewOpenAIFetcher(openaiKey, "", client)
	}
	return providers
}

// newModelOracle builds the live Cached model oracle over the registered
// provider fetchers and wires the `anthropic` reviewer provider key to a
// snapshot, so a reviewer declared `provider: anthropic` is validated against a
// real served-model set rather than always failing open (#3578).
//
// Two postures, keyed on the region-scoped inference config (ADR-062 / #1831):
//
//   - modelBaseURL EMPTY (every deployment today): the anthropic SDK reviewer
//     adapter (planReviewerSet.newAnthropic) and the oracle's claudecode fetcher
//     BOTH talk to Anthropic at the SDK's production default endpoint — the same
//     /v1/models the claudecode fetcher already polls. So the `anthropic` key is
//     ALIASED to the `claudecode` snapshot: no extra fetch, and the #1339
//     submit-time rejection now fires for anthropic reviewers.
//   - modelBaseURL SET: the SDK reviewer is pinned to modelBaseURL, which may
//     serve a DIFFERENT model set than the global endpoint the claudecode
//     fetcher polls. Aliasing there could reject a model the region endpoint
//     actually serves, so a SEPARATE `anthropic` fetcher is registered against
//     the reviewer's OWN endpoint (modelAPIKey, modelBaseURL) and NO alias is
//     set — the snapshot then represents exactly what the reviewer will call.
//
// The optional httpClient is injected by tests (the region fetcher points it at
// an httptest server); production passes none so the Fetcher builds its own
// bounded-timeout client.
func newModelOracle(providers map[string]modeloracle.Fetcher, modelBaseURL, modelAPIKey string, threshold time.Duration, logger *slog.Logger, httpClient ...*http.Client) *modeloracle.Cached {
	var opts []modeloracle.CachedOption
	if modelBaseURL == "" {
		opts = append(opts, modeloracle.WithAlias("anthropic", "claudecode"))
	} else {
		var client *http.Client
		if len(httpClient) > 0 {
			client = httpClient[0]
		}
		providers["anthropic"] = modeloracle.NewAnthropicFetcher(modelAPIKey, modelBaseURL, client)
	}
	return modeloracle.NewCached(providers, threshold, logger, opts...)
}

// modelProviderNames returns the registered provider keys in sorted order for a
// deterministic startup log line.
func modelProviderNames(providers map[string]modeloracle.Fetcher) []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// resolveBudgetLocation resolves an IANA timezone name to a
// *time.Location for the advisory periodic-budget evaluator (#688). A
// missing zoneinfo (minimal container image) or a typo'd name must never
// crash startup, so an unresolvable name falls back to time.UTC with a
// WARN — advisory budgets then evaluate calendar periods in UTC rather
// than the requested zone.
func resolveBudgetLocation(name string, logger *slog.Logger) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		logger.Warn("budget timezone unresolved — falling back to UTC",
			slog.String("requested", name),
			slog.String("error", err.Error()))
		return time.UTC
	}
	return loc
}

// mcpRouteServerConfig builds the mcpserver.Config the /mcp route's factory
// hands to mcpserver.NewServer (ADR-076 / #2390). HTTPTransport is TRUE because
// the route serves the tool registry over an HTTP transport on a long-lived
// daemon: the process cwd is fishhawkd's own checkout, never a caller's, so the
// runner-spawning verbs must refuse an omitted or relative working_dir and
// require an absolute path (#2479). Extracted from the inline factory closure so
// this posture is directly assertable — NewServer returns an opaque *mcp.Server.
//
// allowedRootsRaw is the --mcp-allowed-roots / FISHHAWKD_MCP_ALLOWED_ROOTS
// OS-path-list every path-taking MCP input must resolve inside (E66.63 /
// #3589). An EMPTY list is the FAIL-CLOSED posture, not "unrestricted": the
// route then refuses every path-taking verb with path_outside_allowed_roots.
//
// CredentialSource is mcp_route_request_bearer (#5227): the route builds one
// registry per request around that request's own bearer. LocalHostRungs stays
// false (and StoredLoginPresent nil): this daemon's host and credential store
// are not the caller's, so fishhawk_doctor's credential and model_credential
// rungs report not_applicable here and nothing is read or exec'd.
func mcpRouteServerConfig(backendURL, apiToken, allowedRootsRaw string) mcpserver.Config {
	return mcpserver.Config{
		BackendURL:       backendURL,
		APIToken:         apiToken,
		HTTPTransport:    true,
		AllowedRoots:     splitMCPAllowedRoots(allowedRootsRaw),
		CredentialSource: mcpRouteCredentialSource,
	}
}

// mcpRouteCredentialSource is the /mcp route's credential source label
// (#5227), mirroring backend/internal/mcpserver's credentialSourceRouteBearer.
const mcpRouteCredentialSource = "mcp_route_request_bearer"

// splitMCPAllowedRoots parses an OS path-list (filepath.SplitList: ':' on unix,
// ';' on Windows) into the allow-list, dropping blank entries so a trailing or
// doubled separator is not read as an empty root. A checkout path CONTAINING
// the list separator cannot be expressed — accepted rather than inventing a
// second encoding. Mirrored in backend/cmd/fishhawk-mcp/main.go, which this
// package cannot import.
func splitMCPAllowedRoots(raw string) []string {
	var out []string
	for _, p := range filepath.SplitList(raw) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// registerMCPAllowedRootsFlag registers --mcp-allowed-roots on fs with its
// FISHHAWKD_MCP_ALLOWED_ROOTS environment default and returns the bound value
// runServe reads (E66.63 / #3589).
//
// Extracted from runServe's flag block so the wiring is DIRECTLY assertable:
// runServe boots a daemon, so a test cannot run it to completion to observe the
// parsed value, and asserting only that runServe exits non-zero on an argv
// carrying the flag proves nothing (any other parse failure in the same argv
// satisfies it — the test-vacuity defect this replaces). A test can register
// this helper on its own flag.FlagSet and assert the PRODUCTION flag name, the
// env default and the flag-over-env precedence on the real registration, not on
// a test-local mirror. runServe calls it, so a rename here reddens both.
func registerMCPAllowedRootsFlag(fs *flag.FlagSet) *string {
	return fs.String("mcp-allowed-roots", envOr("FISHHAWKD_MCP_ALLOWED_ROOTS", ""),
		"OS-path-list of absolute checkout roots every path-taking MCP input (working_dir, spec_file) must "+
			"resolve inside on the /mcp route (E66.63 / #3589). Leaving it unset is FAIL CLOSED: /mcp refuses "+
			"every path-taking verb with path_outside_allowed_roots. Containment compares cleaned, "+
			"symlink-resolved paths")
}

// runServe boots the HTTP server with graceful SIGINT/SIGTERM
// handling. Returns the intended process exit code.
func runServe(args []string, logSink io.Writer) int {
	fs := flag.NewFlagSet("fishhawkd serve", flag.ContinueOnError)
	fs.SetOutput(logSink)
	addr := fs.String("addr", envOr("FISHHAWKD_ADDR", ":8080"), "listen address")
	startNonce := fs.String("start-nonce", envOr("FISHHAWKD_START_NONCE", ""),
		"per-start opaque identity token echoed by GET /healthz as start_nonce; empty omits the field. "+
			"scripts/dev sets one per spawn to prove listener identity across pid reuse (#1018)")
	mcpRoute := fs.String("mcp-route", envOr("FISHHAWKD_MCP_ROUTE", "on"),
		"whether to serve the bearer-authenticated MCP surface at /mcp (ADR-076 / #2390): on|off. "+
			"The route is LOOPBACK-ONLY per ADR-033 — with the default --addr=:8080 the daemon binds every "+
			"interface, so /mcp answers 403 until --addr is set to 127.0.0.1:8080. Use off as the explicit "+
			"opt-out for a deployment that binds a non-loopback address on purpose")
	mcpAllowedRoots := registerMCPAllowedRootsFlag(fs)
	oauthIssuer := fs.String("oauth-issuer", envOr("FISHHAWKD_OAUTH_ISSUER", ""),
		"RFC 8414 issuer (https, origin-only, no path) for the OAuth 2.1 authorization server (ADR-076 / #2436); "+
			"empty leaves the AS off. A non-empty but invalid value refuses to start rather than degrading silently")
	oauthResource := fs.String("oauth-resource", envOr("FISHHAWKD_OAUTH_RESOURCE", ""),
		"RFC 8707 resource identifier the AS mints token audiences for; empty defaults to <issuer>/mcp")
	oauthCodeTTL := fs.Duration("oauth-code-ttl", envOrDuration("FISHHAWKD_OAUTH_CODE_TTL", 60*time.Second),
		"authorization-code lifetime for the OAuth AS")
	oauthAccessTokenTTL := fs.Duration("oauth-access-token-ttl", envOrDuration("FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL", 15*time.Minute),
		"access-token lifetime for the OAuth AS (short by design — sessions ride the refresh grant, #2393)")
	oauthRefreshTokenTTL := fs.Duration("oauth-refresh-token-ttl", envOrDuration("FISHHAWKD_OAUTH_REFRESH_TOKEN_TTL", 336*time.Hour),
		"refresh-token lifetime for the OAuth AS")
	oauthLimiterFlags := registerOAuthCIMDLimiterFlags(fs)
	dbURL := fs.String("db", envOr("FISHHAWKD_DATABASE_URL", ""),
		"postgres URL; when empty, /v0/runs endpoints respond 503")
	webhookSecret := fs.String("github-webhook-secret",
		envOr("FISHHAWKD_GITHUB_WEBHOOK_SECRET", ""),
		"shared secret GitHub uses to HMAC-sign webhook deliveries; when empty, /webhooks/github responds 503")
	gitlabWebhookSecret := fs.String("gitlab-webhook-secret",
		envOr("FISHHAWKD_GITLAB_WEBHOOK_SECRET", ""),
		"secret token GitLab sends VERBATIM in X-Gitlab-Token (no HMAC); when empty, /webhooks/gitlab responds 503")
	s3Bucket := fs.String("s3-bucket", envOr("FISHHAWKD_S3_BUCKET", ""),
		"S3 bucket for trace bundle storage; when empty, /v0/runs/{id}/trace responds 503 "+
			"(unless --dev-fixtures or --dev-trace-store selects the in-memory dev store)")
	devFixtures := fs.Bool("dev-fixtures", envOrBool("FISHHAWKD_DEV_FIXTURES", false),
		"DEV ONLY (E72.2 / #3326): register the loopback-only seeded-fixture routes "+
			"(GET/POST /v0/dev/fixtures, POST /v0/dev/sign) so an acceptance preview can materialize "+
			"named scenarios; requires --db (without one the surface stays off). With --s3-bucket unset "+
			"it also selects an in-memory trace store so /v0/runs/{id}/trace is drivable (#1874). "+
			"Enabling it puts the daemon in DEV MODE, which DENIES every forge write (no branch push, "+
			"no pull/merge request opened) and refuses host-dispatch for every caller (E72.13 / #3500); "+
			"if an in-memory trace store was the only thing you wanted, use --dev-trace-store instead. "+
			"Never enable in production")
	devStubForge := fs.Bool("dev-stub-forge", envOrBool("FISHHAWKD_DEV_STUB_FORGE", false),
		"DEV ONLY (E72.3 / #3327): serve GitHub and GitLab from an in-process stub forge and register "+
			"the loopback-only /v0/dev/forge* control routes so an acceptance preview can seed forge state "+
			"and dispatch signed webhook deliveries without a real forge. Refuses to coexist with a "+
			"configured GitHub App or GitLab token; defaults both webhook secrets when unset. "+
			"Enabling it puts the daemon in DEV MODE, which DENIES every forge write (no branch push, "+
			"no pull/merge request opened) and refuses host-dispatch for every caller (E72.13 / #3500). "+
			"Never enable in production")
	devTraceStore := fs.Bool("dev-trace-store", envOrBool("FISHHAWKD_DEV_TRACE_STORE", false),
		"DEV ONLY (E45.76 / #3601): with --s3-bucket unset, select the in-memory trace store so "+
			"/v0/runs/{id}/trace is drivable WITHOUT mounting any dev surface — unlike --dev-fixtures "+
			"this does NOT put the daemon in dev mode, so forge writes stay live. The store is "+
			"EPHEMERAL: every trace bundle is lost when fishhawkd restarts, so prefer the durable "+
			"answer, FISHHAWKD_S3_BUCKET plus 'make s3-init', for a real local loop")
	s3Region := fs.String("s3-region", envOr("FISHHAWKD_S3_REGION", "us-east-1"),
		"AWS region for the trace bundle bucket")
	s3Endpoint := fs.String("s3-endpoint", envOr("FISHHAWKD_S3_ENDPOINT", ""),
		"override the S3 endpoint (e.g. http://rustfs:9000 in dev); empty uses the AWS default")
	githubAppIDStr := fs.String("github-app-id", envOr("FISHHAWKD_GITHUB_APP_ID", ""),
		"GitHub App numeric ID; required to issue installation tokens")
	githubAppKeyFile := fs.String("github-app-private-key-file",
		envOr("FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE", ""),
		"path to the GitHub App's PEM-encoded RSA private key")
	projectsToken := fs.String("projects-token",
		envOr("FISHHAWKD_PROJECTS_TOKEN", ""),
		"optional user PAT/UAT with the `project` scope; lets fishhawk_file_issue board items on a USER-owned Projects v2 board, which App installation tokens cannot reach")
	// Configurable GitHub / OAuth endpoints (E44.2 / #1826) for GitHub
	// Enterprise Server (Mode 1, self-hosted) and data-resident GitHub
	// Enterprise Cloud <slug>.ghe.com (Mode 2). Empty = unset → keep the
	// github.com / api.github.com defaults, so existing deployments are
	// unchanged. resolveGitHubEndpoints threads these onto the four
	// already-override-capable GitHub clients.
	githubAPIURL := fs.String("github-api-url",
		envOr("FISHHAWKD_GITHUB_API_URL", ""),
		"GitHub REST + App API base URL (e.g. https://ghes.example.com/api/v3); empty → https://api.github.com")
	githubUploadURL := fs.String("github-upload-url",
		envOr("FISHHAWKD_GITHUB_UPLOAD_URL", ""),
		"GitHub release-asset upload host; empty → https://uploads.github.com")
	// Optional Mode-2 host allowlist (E44.15 / #2093): fail-closed pinning of the
	// resolved per-installation base URL host. Empty → scheme/parse validation
	// only (today's posture); non-empty restricts minting to allowlisted hosts.
	githubInstallationHostAllowlist := fs.String("github-installation-host-allowlist",
		envOr("FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST", ""),
		"optional comma-separated allowlist of hosts the per-installation (Mode 2) base URL may resolve to; each entry is an exact host or a leading-dot suffix (.ghe.com); empty → scheme/parse validation only")
	oauthAuthorizeURL := fs.String("oauth-authorize-url",
		envOr("FISHHAWKD_OAUTH_AUTHORIZE_URL", ""),
		"GitHub OAuth authorize URL; empty → https://github.com/login/oauth/authorize")
	oauthTokenURL := fs.String("oauth-token-url",
		envOr("FISHHAWKD_OAUTH_TOKEN_URL", ""),
		"GitHub OAuth token URL; empty → https://github.com/login/oauth/access_token")
	oauthUserURL := fs.String("oauth-user-url",
		envOr("FISHHAWKD_OAUTH_USER_URL", ""),
		"GitHub OAuth user-profile URL; empty → https://api.github.com/user")
	oauthOrgsURL := fs.String("oauth-orgs-url",
		envOr("FISHHAWKD_OAUTH_ORGS_URL", ""),
		"GitHub OAuth user-orgs URL; empty → https://api.github.com/user/orgs")
	// Single-tenant deployment profile (ADR-057 Mode 1, E44.9 / #1833).
	// EVERY flag here defaults to EMPTY on purpose: the ACCOUNT KEY ALONE is
	// the enablement signal, and the github / enterprise / member defaults are
	// applied internally (account.EnsureSingleTenantAccount) only after the
	// profile is enabled. Making them flag defaults would either enable the
	// profile on every hosted boot or make the missing-key guard unreachable.
	// Setting any other --single-tenant-* flag with the key empty is a startup
	// ERROR, not a silent fall-through to hosted mode.
	singleTenantAccountKey := fs.String("single-tenant-account-key",
		envOr("FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY", ""),
		"enterprise slug / org login / GitLab group path of the ONE implicit account a self-hosted deployment admits through (ADR-057 Mode 1). Empty = hosted multi-tenant (no bootstrap); setting it bootstraps that account at startup so every member of it auto-joins at sign-in.")
	singleTenantGranularity := fs.String("single-tenant-granularity",
		envOr("FISHHAWKD_SINGLE_TENANT_GRANULARITY", ""),
		"tier the single-tenant account key names: enterprise | organization | group | user. Empty defaults to enterprise ONCE --single-tenant-account-key is set; setting it alone is a startup error. Use 'user' for a personal-namespace install (account key = your forge login, admitted with no forge membership read).")
	singleTenantAutoJoinRole := fs.String("single-tenant-auto-join-role",
		envOr("FISHHAWKD_SINGLE_TENANT_AUTO_JOIN_ROLE", ""),
		"role granted to members auto-joining the single-tenant account. Empty defaults to member ONCE --single-tenant-account-key is set; an account with no auto-join role admits nobody.")
	singleTenantDisplayName := fs.String("single-tenant-display-name",
		envOr("FISHHAWKD_SINGLE_TENANT_DISPLAY_NAME", ""),
		"cosmetic display name for the single-tenant account; empty stores NULL.")
	singleTenantProvider := fs.String("single-tenant-provider",
		envOr("FISHHAWKD_SINGLE_TENANT_PROVIDER", ""),
		"forge the single-tenant account key belongs to: github | gitlab. Empty defaults to github ONCE --single-tenant-account-key is set; setting it alone is a startup error.")
	jiraBaseURL := fs.String("jira-base-url",
		envOr("FISHHAWKD_JIRA_BASE_URL", ""),
		"Jira Cloud instance base URL (e.g. https://acme.atlassian.net); with --jira-email + --jira-api-token, enables the jira work-item provider")
	jiraEmail := fs.String("jira-email",
		envOr("FISHHAWKD_JIRA_EMAIL", ""),
		"Jira account email for HTTP Basic auth (secret: never logged); required with --jira-base-url + --jira-api-token to enable the jira provider")
	jiraAPIToken := fs.String("jira-api-token",
		envOr("FISHHAWKD_JIRA_API_TOKEN", ""),
		"Jira API token for HTTP Basic auth (secret: never logged); required with --jira-base-url + --jira-email to enable the jira provider")
	gitlabBaseURL := fs.String("gitlab-base-url",
		envOr("FISHHAWKD_GITLAB_BASE_URL", ""),
		"GitLab instance base URL (e.g. https://gitlab.com or a self-managed host); with --gitlab-token, enables the gitlab work-item provider")
	gitlabToken := fs.String("gitlab-token",
		envOr("FISHHAWKD_GITLAB_TOKEN", ""),
		"GitLab access token for PRIVATE-TOKEN auth (secret: never logged); required with --gitlab-base-url to enable the gitlab provider")
	// Per-forge Mode-2 host allowlist for GitLab (E44.16 / #2094). Kept SEPARATE
	// from --github-installation-host-allowlist: a forge-agnostic workspace's
	// github.com install and gitlab.com group resolve to different hosts, so one
	// allowlist cannot cover both. Empty → scheme/parse validation only.
	gitlabInstallationHostAllowlist := fs.String("gitlab-installation-host-allowlist",
		envOr("FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST", ""),
		"optional comma-separated allowlist of hosts the per-installation GitLab (Mode 2) base URL may resolve to; each entry is an exact host or a leading-dot suffix (.gitlab.example.com); empty → scheme/parse validation only")
	workmgmtConventions := fs.String("workmgmt-conventions",
		envOr("FISHHAWKD_WORKMGMT_CONVENTIONS", ""),
		"path to a YAML work-management conventions file served for every repo; parsed fail-fast at startup. Empty uses the shipped default. A per-repo in-repo loader is a follow-up (#2022)")
	workmgmtAllowedDestinations := fs.String("workmgmt-allowed-destinations",
		envOr("FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS", ""),
		"comma-separated <account-key>:<provider>:<destination-key> exceptions to the per-repo conventions destination binding (E44.14 / #2090); empty means strict binding. A malformed value FAILS startup rather than degrading to strict")
	enableSLATimer := fs.Bool("enable-sla-timer",
		envOr("FISHHAWKD_ENABLE_SLA_TIMER", "false") == "true",
		"start the approval SLA timeout ticker; off by default to keep dev runs from racing with the timer")
	slaInterval := fs.Duration("sla-interval",
		60*time.Second,
		"SLA ticker scan interval; 60s default fits hour-grained SLAs comfortably")
	repoACLTTL := fs.Duration("repo-acl-ttl",
		envOrDuration("FISHHAWKD_REPO_ACL_TTL", repoacl.DefaultTTL),
		"freshness window for a mirrored per-identity forge repo permission (ADR-057 Amendment A2 / #2071). A grant or a revocation made on the forge is reflected in workspace read filtering within this window; shorter is safer but spends more forge rate limit on cold reads. Non-positive falls back to the default")
	enableDispatchWatchdog := fs.Bool("enable-dispatch-watchdog",
		envOr("FISHHAWKD_ENABLE_DISPATCH_WATCHDOG", "false") == "true",
		"start the dispatch watchdog ticker (E8.4); fails category-C any stage stuck in 'dispatched' past --dispatch-watchdog-timeout. Off by default for the same dev-loop reason as --enable-sla-timer")
	dispatchWatchdogTimeout := fs.Duration("dispatch-watchdog-timeout",
		1*time.Hour,
		"how long a stage may stay in 'dispatched' before the watchdog fails it as infrastructure failure. Measured from DISPATCH (stages.dispatched_at, migration 0072) — NOT from the last progress heartbeat and NOT from the last row write — so a heartbeating-but-wedged stage is still failed on its dispatch-relative deadline (#2744). SIZING: the 1h default sits at the same boundary as the runner's 3600s agent wall clock, and a healthy implement pass has been observed at 59m49s, so the false-positive margin is thin at the default — settle this before enabling. Covers GitHub Actions dispatch + queue + first checkin")
	dispatchWatchdogInterval := fs.Duration("dispatch-watchdog-interval",
		60*time.Second,
		"dispatch watchdog scan interval")
	// Stall watch (#5497): page-only, beside the dispatch watchdog's knobs.
	enableStallWatch := fs.Bool("enable-stall-watch",
		envOr("FISHHAWKD_ENABLE_STALL_WATCH", "false") == "true",
		"start the stall watch ticker (#5497); pages the operator when a failed stage, or a dispatchable decomposition child, has seen no operator or driver act past --stall-watch-threshold, or when a merge dispatch has occupied its base past the merge-queue approval wait (ADR-112, not --stall-watch-threshold; ADR-152 D2). Page-only: it never retries, revives, merges or dispatches. Off by default")
	stallWatchThreshold := fs.Duration("stall-watch-threshold",
		stallwatch.DefaultThreshold,
		"how long a failed stage or an undispatched decomposition child may go with no operator or driver act before the stall watch pages")
	stallWatchInterval := fs.Duration("stall-watch-interval",
		stallwatch.DefaultInterval,
		"stall watch scan interval")
	stallWatchLookback := fs.Duration("stall-watch-lookback",
		stallwatch.DefaultLookback,
		"how far back the stall watch scans terminal-failed runs, by created_at and failure time; must be at least --stall-watch-threshold")
	enableReactionPoller := fs.Bool("enable-reaction-poller",
		envOr("FISHHAWKD_ENABLE_REACTION_POLLER", "false") == "true",
		"start the reaction-polling worker (#360); polls Fishhawk plan comments for approval-shaped reactions GitHub doesn't deliver via webhooks. Off by default — only useful when there's a GitHub App + audit repo wired")
	reactionPollerFastInterval := fs.Duration("reaction-poller-fast-interval",
		reactionpoller.DefaultFastInterval,
		"fast-tier cadence for the reaction poller — applies to plan comments younger than --reaction-poller-age-threshold")
	reactionPollerSlowInterval := fs.Duration("reaction-poller-slow-interval",
		reactionpoller.DefaultSlowInterval,
		"slow-tier cadence for the reaction poller — applies to plan comments older than --reaction-poller-age-threshold")
	reactionPollerAgeThreshold := fs.Duration("reaction-poller-age-threshold",
		reactionpoller.DefaultAgeThreshold,
		"plan-comment age at which the reaction poller switches from fast to slow cadence")
	enableMergeReconciler := fs.Bool("enable-merge-reconciler",
		envOr("FISHHAWKD_ENABLE_MERGE_RECONCILER", "false") == "true",
		"start the merge-status reconciler (ADR-031 Phase 1); resolves a run's review gate on a verified PR merge state when the pull_request.closed webhook was missed. Off by default — only useful with a GitHub App wired. See --merge-reconciler-interval for the rate-limit caveat at scale.")
	mergeReconcilerInterval := fs.Duration("merge-reconciler-interval",
		mergereconciler.DefaultInterval,
		"merge-status reconciler scan interval. Each tick makes one GitHub GetPullRequest call per parked review stage with no per-stage cooldown; tune this upward at scale to stay within GitHub REST rate limits (5,000/hour per installation).")
	enableDeployReconciler := fs.Bool("enable-deploy-reconciler",
		envOr("FISHHAWKD_ENABLE_DEPLOY_RECONCILER", "false") == "true",
		"start the deploy reconciler (#1386 / E23.6); polls a delegating deploy stage's external GitHub Actions run to a terminal outcome and resolves the stage. Off by default — only useful with a GitHub App wired. See --deploy-reconciler-interval for the rate-limit caveat at scale.")
	deployReconcilerInterval := fs.Duration("deploy-reconciler-interval",
		deployreconciler.DefaultInterval,
		"deploy reconciler scan interval. Each tick makes up to one GitHub GetWorkflowRun call per parked deploy stage with no per-stage cooldown; tune this upward at scale to stay within GitHub REST rate limits (5,000/hour per installation).")
	enableMergeOutcomeObserver := fs.Bool("enable-merge-outcome-observer",
		envOr("FISHHAWKD_ENABLE_MERGE_OUTCOME_OBSERVER", "false") == "true",
		"start the merge-outcome CI observer (E82.2 / #3779); records each merged run's merge-commit CI conclusion (run_merge_ci_observed), fixed at merged_at + --merge-outcome-ci-window. Off by default — only useful with a GitHub App wired. See backend/internal/mergeoutcome/README.md.")
	mergeOutcomeInterval := fs.Duration("merge-outcome-interval",
		mergeoutcome.DefaultCIInterval,
		"merge-outcome CI observer scan interval. Each tick makes at most 20 forge evaluations (one GetPullRequest plus 1-5 check-run pages each).")
	mergeOutcomeCIWindow := fs.Duration("merge-outcome-ci-window",
		mergeoutcome.DefaultCIWindow,
		"maturity window for the merge-outcome CI observer: a merge commit's CI conclusion is fixed as of forge merged_at plus this window.")
	reviewResolution := fs.String("review-resolution",
		envOr("FISHHAWKD_REVIEW_RESOLUTION", reviewresolver.DefaultResolution),
		"deployment-level review-gate resolution provider (ADR-031 Phase 2; default github_merge). Selects which reviewresolver.Resolver the merge-status reconciler routes through. An unknown value fails startup (fail closed) rather than silently defaulting — succeeded must always mean a verified GitHub merge.")
	enableChildCompletionSweeper := fs.Bool("enable-child-completion-sweeper",
		envOr("FISHHAWKD_ENABLE_CHILD_COMPLETION_SWEEPER", "false") == "true",
		"start the child-completion sweeper (#455 / ADR-025 D4); transitions parent stages parked in awaiting_children once their decomposed children all reach terminal states. Off by default to match the other tickers' dev-loop posture.")
	childCompletionInterval := fs.Duration("child-completion-interval",
		60*time.Second,
		"child-completion sweeper scan interval; 60s is the upper bound on parent latency after the last child terminates")
	enableCampaignDriver := fs.Bool("enable-campaign-driver",
		envOr("FISHHAWKD_ENABLE_CAMPAIGN_DRIVER", "false") == "true",
		"start the campaign-driver ticker (E25.5 / #1444 / ADR-047 Track C); mechanically advances each running campaign — starts runs for dependency-eligible issues and settles items when their runs reach terminal. Off by default to match the other tickers' dev-loop posture.")
	campaignDriverInterval := fs.Duration("campaign-driver-interval",
		campaigndriver.DefaultInterval,
		"campaign-driver scan interval; 60s is the upper bound on campaign-advancement latency after a run terminates")
	campaignDriverWorkflowID := fs.String("campaign-driver-workflow-id",
		envOr("FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_ID", "feature_change"),
		"workflow id the campaign driver starts for each eligible campaign issue. A campaign carries no workflow context (E25.2), so the driver fetches this workflow from the repo's spec at --campaign-driver-workflow-ref. An expedited (hotfix) item runs under the workflow its hotfix recorded instead (#4234). The value also selects the workflow whose implement-stage forbidden_paths the advisory campaign admission screen checks, reported as admission_screen.workflow_id (#5267).")
	campaignDriverWorkflowRef := fs.String("campaign-driver-workflow-ref",
		envOr("FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_REF", ""),
		"git ref the campaign driver fetches the workflow spec at (empty = the repo's default branch). The fetched blob SHA becomes each started run's workflow_sha.")
	enableScheduler := fs.Bool("enable-scheduler",
		envOr("FISHHAWKD_ENABLE_SCHEDULER", "false") == "true",
		"start the workflow scheduler (E79.1 / #3725); starts each workflow that declares a `schedule` (and lists scheduled in applies_to.trigger) once per due cron window, through the same POST /v0/runs admission controls a hand-started run passes. A scheduled run still stops at every gate. Off by default to match the other tickers' dev-loop posture; needs a database, the GitHub App and --scheduler-repos, and logs why when one is missing.")
	schedulerInterval := fs.Duration("scheduler-interval",
		scheduler.DefaultInterval,
		"scheduler scan interval; the upper bound on how late after a cron fire its run is started (a cron's finest grain is one minute, so a shorter interval buys nothing)")
	schedulerRepos := fs.String("scheduler-repos",
		envOr("FISHHAWKD_SCHEDULER_REPOS", ""),
		"comma-separated owner/name repositories whose .fishhawk/workflows.yaml the scheduler reads at the default branch each tick. Required for --enable-scheduler to start the ticker. A malformed entry fails startup.")
	acceptanceSpecProvisionerRepos := fs.String("acceptance-spec-provisioner-repos",
		envOr("FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", ""),
		"comma-separated owner/name repositories entitled to run a spec-declared acceptance provisioner (target.provision, ADR-160 D3 / #5989); env FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS. An entry matches the run record's repository case-folded; there is no wildcard, and unset or empty entitles no repository, so the signed /prompt refuses every target.provision acceptance stage 409 acceptance_provisioner_not_enabled. A malformed entry fails startup.")
	schedulerRunnerKind := fs.String("scheduler-runner-kind",
		envOr("FISHHAWKD_SCHEDULER_RUNNER_KIND", runpkg.RunnerKindGitHubActions),
		"runner_kind every scheduled run is created with (a POST /v0/runs runner_kind; default github_actions). With local, a started run parks at awaiting_host_dispatch until a host dispatches it — the scheduler does not auto-dispatch. An unknown value fails startup.")
	autoStartRunnerKind := fs.String("auto-start-runner-kind",
		envOr("FISHHAWKD_AUTO_START_RUNNER_KIND", runpkg.RunnerKindGitHubActions),
		"runner_kind both auto-start paths mint runs with (#4525): the GitHub webhook intake (a labeled issue or a /fishhawk run comment) and the campaign driver (--enable-campaign-driver). github_actions (the default) or local. With local, the webhook intake fires NO fishhawk.yml workflow_dispatch: the run's first stage parks at awaiting_host_dispatch until a host dispatches it (fishhawk_run_stage / fishhawk_dispatch_stage); the campaign driver starts local item runs bound to the campaign's working_dir and refuses (campaign_auto_start_refused) a campaign that binds none. A campaign's recorded runner_kind wins over this flag. gitlab_ci and any other value fail startup (the GitHub intake cannot fire a GitLab pipeline). --scheduler-runner-kind is separate.")
	alertSourcesFile := fs.String("alert-sources-file",
		envOr("FISHHAWKD_ALERT_SOURCES_FILE", ""),
		"YAML file declaring the alert sources the HMAC-authenticated POST /v0/triggers/alert ingress accepts (E35.4 / #1601, ADR-053): per source an id, the env var holding its HMAC secret (>= 32 bytes; secrets never live in the file), the repo incidents are filed in, and auto_start (default false). Empty (the default) leaves the ingress off — the route answers 503. A malformed file, an unknown key, or a missing or short secret fails startup. Contract: backend/internal/alerttrigger/README.md.")
	alertReplayWindow := fs.String("alert-replay-window",
		envOr("FISHHAWKD_ALERT_REPLAY_WINDOW", alerttrigger.DefaultReplayWindow.String()),
		"timestamp tolerance of the alert ingress: a request signed further than this from the server clock, in either direction, is refused 401 alert_replayed. A Go duration in (0, 15m]; default 5m. An unparseable or out-of-range value fails startup.")
	mergeCandidateTransfer := fs.String("merge-candidate-transfer",
		envOr("FISHHAWKD_MERGE_CANDIDATE_TRANSFER", defaultMergeCandidateTransferMode),
		"ADR-096 merge-candidate verdict transfer across an independent clean base advance (E87.2 / #4293): off | shadow | enforce; default shadow (ADR-098 D3). shadow never skips a pass and records the would-be decision; enforce transfers a passed verdict and skips the pass; off computes nothing. Any other value fails startup. Needs git and go on fishhawkd's PATH, or every decision is undecidable (fail closed). Contract: backend/README.md.")
	mergeQueueApprovalWait := fs.String("merge-queue-approval-wait",
		envOr("FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT", server.DefaultMergeQueueApprovalWait.String()),
		"ADR-112 R3 head-of-line approval wait (#4632): how long a merge-queue entry whose forge approval does not qualify (review required, dismissed, absent, undetermined, truncated) holds the head of the line before it YIELDS its place. A Go duration; default 30m. A non-positive or unparseable value fails startup. Contract: backend/README.md.")
	mergeQueueGateWait := fs.String("merge-queue-gate-wait",
		envOr("FISHHAWKD_MERGE_QUEUE_GATE_WAIT", ""),
		"docs/adr/112 A3.2 merge-gate window (#4780): how long a merge-queue head of line whose required checks are pending, unreported or unreadable, or whose implement-review round is settling, holds the head of the line (once per admission epoch, from a 3-hold budget refilled one per hour) before it YIELDS merge_checks_pending or merge_review_pending. A Go duration; empty (the default) means the --merge-queue-approval-wait value. A non-positive or unparseable value fails startup. Contract: backend/README.md.")
	mergeWindowWaitBound := fs.String("merge-window-wait-bound",
		envOr("FISHHAWKD_MERGE_WINDOW_WAIT_BOUND", server.DefaultMergeWindowWaitBound.String()),
		"ADR-156 operator merge window wait bound (#5753): how long a window may wait to take effect before the server records merge_window_wait_overdue ONCE; the window keeps waiting. A Go duration; default 30m. A per-request wait_bound_seconds (60..86400) overrides it. A non-positive or unparseable value fails startup. Contract: backend/README.md.")
	mergeWindowOpenBound := fs.String("merge-window-open-bound",
		envOr("FISHHAWKD_MERGE_WINDOW_OPEN_BOUND", server.DefaultMergeWindowOpenBound.String()),
		"ADR-156 operator merge window open bound (#5753): how long a window may stay in effect before the server closes it open_bound_expired and admission resumes. A Go duration; default 15m. A per-request open_bound_seconds (60..86400) overrides it. A non-positive or unparseable value fails startup. Contract: backend/README.md.")
	// ADR-151 D5 watch all-stop expiry bound (#6185): the register / resolve /
	// apply seam lives in the server package (watch_all_stop_bound_flag.go)
	// so a server test drives the same chain into server.New.
	watchAllStopMaxExpiry := server.RegisterWatchAllStopMaxExpiry(fs, os.Getenv)
	enableInvariantMonitor := fs.Bool("enable-invariant-monitor",
		envOr("FISHHAWKD_ENABLE_INVARIANT_MONITOR", "false") == "true",
		"start the self-consistency invariant monitor (#764); periodically auto-reconciles the safe {all stages terminal, run non-terminal} class and surfaces (audit + WARN log) the unrecoverable {review awaiting_approval, null pull_request_url on a push-and-open-pr run} class. Off by default to match the other tickers' dev-loop posture.")
	invariantMonitorInterval := fs.Duration("invariant-monitor-interval",
		60*time.Second,
		"invariant monitor scan interval")
	enableOpsMonitor := fs.Bool("enable-ops-monitor",
		envOrBool("FISHHAWKD_ENABLE_OPS_MONITOR", false),
		"start the host and process health monitor (E85.1 / #4142): disk free space, sampled GOCACHE size, load vs "+
			"cores, Docker and Postgres reachability (EIO indicator), fishhawk-runner processes whose stage is "+
			"terminal, and (E85.2 / #4146) the amendment_window and amendment_terminal probes: pending scope "+
			"amendments whose decision window is closing or whose stage is terminal. Each failing condition writes "+
			"one ops_probe_failed audit row and, with "+
			"--ops-monitor-notify-issue, one issue comment per quiet window. E85.11 / #4330 adds the memory and "+
			"workload_containers host-health probes and load attribution; each hysteresis crossing also writes one "+
			"ops_monitor_alert row. Off by default; an invalid --ops-monitor-* value fails startup only when this is on")
	opsMonitorFlagSet := registerOpsMonitorFlags(fs)
	registerOpsMonitorDispatchHoldFlag(fs, opsMonitorFlagSet)
	oidcAudience := fs.String("oidc-audience",
		envOr("FISHHAWKD_OIDC_AUDIENCE", ""),
		"GitHub Actions OIDC audience the signing-key endpoint requires; when set, callers must present a valid id_token whose aud matches this value. The runner sends none yet, so setting this stops it from getting a key")
	oidcJWKSURL := fs.String("oidc-jwks-url",
		envOr("FISHHAWKD_OIDC_JWKS_URL", ""),
		"override the JWKS URL (defaults to GitHub's published endpoint); useful for testing")
	oauthClientID := fs.String("oauth-client-id",
		envOr("FISHHAWKD_OAUTH_CLIENT_ID", ""),
		"GitHub OAuth App client_id for the /v0/auth/* sign-in flow; empty disables the endpoints")
	oauthClientSecret := fs.String("oauth-client-secret",
		envOr("FISHHAWKD_OAUTH_CLIENT_SECRET", ""),
		"GitHub OAuth App client_secret; required when --oauth-client-id is set")
	oauthCallbackURL := fs.String("oauth-callback-url",
		envOr("FISHHAWKD_OAUTH_CALLBACK_URL", ""),
		"public URL of /v0/auth/github/callback; required when --oauth-client-id is set")
	oauthRedirectAfterLogin := fs.String("oauth-redirect-after-login",
		envOr("FISHHAWKD_OAUTH_REDIRECT_AFTER_LOGIN", "/"),
		"URL the callback handler redirects to on successful sign-in (must be a relative path)")
	// GitLab browser sign-in (E44.22 / #2109). Per-deployment OAuth credentials
	// for /v0/auth/gitlab/*, mirroring the GitHub OAuth leg. The endpoint host is
	// FISHHAWKD_GITLAB_BASE_URL (the same base the login-gate group lister uses);
	// these three add the browser sign-in credentials on top. All-three-or-error,
	// like the GitHub trio.
	gitlabOAuthClientID := fs.String("gitlab-oauth-client-id",
		envOr("FISHHAWKD_GITLAB_OAUTH_CLIENT_ID", ""),
		"GitLab (group-scoped) OAuth application client_id for the /v0/auth/gitlab/* sign-in flow; empty disables the endpoints (503)")
	gitlabOAuthClientSecret := fs.String("gitlab-oauth-client-secret",
		envOr("FISHHAWKD_GITLAB_OAUTH_CLIENT_SECRET", ""),
		"GitLab OAuth application client_secret; required when --gitlab-oauth-client-id is set")
	gitlabOAuthCallbackURL := fs.String("gitlab-oauth-callback-url",
		envOr("FISHHAWKD_GITLAB_OAUTH_CALLBACK_URL", ""),
		"public URL of /v0/auth/gitlab/callback; required when --gitlab-oauth-client-id is set")
	// GitLab DEVICE-flow application (E66.4 / #2392, binding constraint 7).
	// This is a SEPARATE, non-Confidential GitLab application from the
	// browser-sign-in trio above, and there is deliberately NO fallback
	// between them: the browser leg sends a client_secret in ExchangeCode
	// (which requires a Confidential application) while RFC 8628 §3.4
	// specifies the device access-token request as client_id-only for a
	// public client. No citable GitLab documentation was found stating that
	// ONE application serves both, so the no-fallback design rests on the
	// absence of that citation rather than on a positive finding.
	gitlabDeviceClientID := fs.String("gitlab-device-client-id",
		envOr("FISHHAWKD_GITLAB_DEVICE_CLIENT_ID", ""),
		"client_id of a NON-Confidential GitLab application for the RFC 8628 device flow (`fishhawk token login --provider gitlab`); distinct from --gitlab-oauth-client-id, which must be Confidential; requires --gitlab-base-url")
	operatorRepo := fs.String("oauth-operator-repo",
		envOr("FISHHAWKD_OPERATOR_REPO", ""),
		"owner/name repository the OAuth token-mint gate (POST /v0/tokens/login, E39.3 / #1708) reads a "+
			"verified subject's permission tier on; a subject must hold at least --operator-min-permission "+
			"to mint a token. Empty leaves the mint endpoint at 503 tokens_unconfigured (fail closed)")
	operatorMinPermission := fs.String("operator-min-permission",
		envOr("FISHHAWKD_OPERATOR_MIN_PERMISSION", "write"),
		"minimum repository permission (none|read|triage|write|maintain|admin) a verified subject must hold "+
			"on --oauth-operator-repo to mint an OAuth token (E39.3 / #1708); default write. An unrecognized "+
			"value fails startup (fail closed) rather than silently under-gating")
	homeRegion := fs.String("home-region",
		envOr("FISHHAWKD_HOME_REGION", ""),
		"the region THIS cell serves (ADR-062, E44.7 / #1831), e.g. us or eu. Empty disables the "+
			"region-pin surface entirely: a routed request carrying a directory handoff is then REFUSED "+
			"(503), never served as though the handoff were absent. Requests carrying no fh_* parameters "+
			"are unaffected, so a single-cell deployment behaves identically with or without this flag")
	handoffSecret := fs.String("handoff-secret",
		envOr("FISHHAWKD_HANDOFF_SECRET", ""),
		"HMAC-SHA256 key this cell shares with the directory plane to verify signed handoffs "+
			"(ADR-062, E44.7 / #1831). Empty disables the region-pin surface on the same fail-closed "+
			"terms as an empty --home-region; BOTH must be set for the surface to be constructed")
	externalURL := fs.String("external-url",
		envOr("FISHHAWKD_EXTERNAL_URL", ""),
		"operator-facing root URL for the SPA, e.g. https://app.fishhawk.example.com; used to build links in surfaces that escape the backend (today: GitHub Check Runs). Empty disables the publish-to-GitHub paths cleanly.")
	webDir := fs.String("web-dir",
		envOr("FISHHAWKD_WEB_DIR", ""),
		"directory with the built Web UI (frontend/dist); when set, fishhawkd serves it for every page address the API doesn't own, so the UI and the API share one port. Empty serves the API only")
	anthropicAPIKey := fs.String("anthropic-api-key",
		envOr("FISHHAWKD_ANTHROPIC_API_KEY", ""),
		"Anthropic API key for plan-review agent invocations; when empty, plan review is gateless regardless of spec config")
	planReviewModel := fs.String("plan-review-model",
		envOr("FISHHAWKD_PLAN_REVIEW_MODEL", "claude-sonnet-4-6"),
		"Anthropic model to use for plan-review agent invocations")
	enableLocalClaudeReviewer := fs.Bool("enable-local-claude-reviewer",
		envOr("FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER", "false") == "true",
		"opt-in local-mode plan review: spawn the `claude` CLI as a subprocess instead of calling the Anthropic API. Ignored when --anthropic-api-key is set. Off by default")
	localClaudeBinary := fs.String("local-claude-binary",
		envOr("FISHHAWKD_LOCAL_CLAUDE_BINARY", "claude"),
		"executable name or path for the local-mode `claude` CLI; used only when --enable-local-claude-reviewer is set")
	localClaudeModel := fs.String("local-claude-model",
		envOr("FISHHAWKD_LOCAL_CLAUDE_MODEL", "claude-sonnet-4-6"),
		"model the local-mode `claude` CLI uses for plan review; used only when --enable-local-claude-reviewer is set")
	enableCodexReviewer := fs.Bool("enable-codex-reviewer",
		envOr("FISHHAWKD_ENABLE_CODEX_REVIEWER", "false") == "true",
		"opt-in Codex plan review: spawn the `codex` CLI as a subprocess for advisory review. Lower precedence than --anthropic-api-key and --enable-local-claude-reviewer. Off by default")
	codexBinary := fs.String("codex-reviewer-binary",
		envOr("FISHHAWKD_CODEX_BINARY", "codex"),
		"executable name or path for the Codex reviewer CLI; used only when --enable-codex-reviewer is set")
	codexModel := fs.String("codex-reviewer-model",
		envOr("FISHHAWKD_CODEX_MODEL", ""),
		"model the Codex reviewer runs, passed to `codex exec --model`, and recorded for its invocations (the self-review guard compares it to the plan's GeneratedBy.Model); empty inherits the host ~/.codex config; used only when --enable-codex-reviewer is set")
	codexEffort := fs.String("codex-reviewer-effort",
		envOr("FISHHAWKD_CODEX_REASONING_EFFORT", ""),
		"reasoning effort passed to the Codex reviewer as a model_reasoning_effort config override, e.g. low/medium/high; empty inherits the host ~/.codex config; used only when --enable-codex-reviewer is set")
	openAIAPIKey := fs.String("openai-api-key",
		envOr("FISHHAWKD_OPENAI_API_KEY", ""),
		"OpenAI API key forwarded as OPENAI_API_KEY to the Codex reviewer subprocess; empty is fine when Codex is authenticated via a ChatGPT login on the host")
	enableAntigravityReviewer := fs.Bool("enable-antigravity-reviewer",
		envOr("FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER", "false") == "true",
		"opt-in Antigravity plan review: spawn the `agy` CLI as a subprocess for advisory review. Lower precedence than --anthropic-api-key, --enable-local-claude-reviewer, and --enable-codex-reviewer. Off by default")
	antigravityBinary := fs.String("antigravity-reviewer-binary",
		envOr("FISHHAWKD_ANTIGRAVITY_BINARY", "agy"),
		"executable name or path for the Antigravity reviewer CLI; used only when --enable-antigravity-reviewer is set")
	antigravityModel := fs.String("antigravity-reviewer-model",
		envOr("FISHHAWKD_ANTIGRAVITY_MODEL", ""),
		"model the Antigravity reviewer runs, passed to `agy --model`; empty inherits the host `agy` default; used only when --enable-antigravity-reviewer is set")
	antigravityEffort := fs.String("antigravity-reviewer-effort",
		envOr("FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT", ""),
		"reasoning effort passed to the Antigravity reviewer via `agy --effort`, e.g. low/medium/high/xhigh/max; empty inherits the host `agy` default; used only when --enable-antigravity-reviewer is set")
	geminiAPIKey := fs.String("gemini-api-key",
		envOr("FISHHAWKD_GEMINI_API_KEY", ""),
		"Gemini API key forwarded as GEMINI_API_KEY to the Antigravity reviewer subprocess (enabling modelProvider=gemini); empty is fine when `agy` is authenticated via a host Google login")
	modelBaseURL := fs.String("model-base-url",
		envOr("FISHHAWKD_MODEL_BASE_URL", ""),
		"region-scoped inference endpoint for the Anthropic SDK reviewer (ADR-062, E44.7 / #1831). "+
			"Empty uses the SDK default (api.anthropic.com), which is the single-cell posture. "+
			"Selection is process-level: every plan- and implement-review call this cell makes targets this endpoint")
	modelAPIKey := fs.String("model-api-key",
		envOr("FISHHAWKD_MODEL_API_KEY", ""),
		"API key presented to --model-base-url. Empty falls back to --anthropic-api-key ONLY when "+
			"--model-base-url is also empty (the single-cell posture, which needs neither flag); with a "+
			"custom endpoint configured and this key unset the adapter presents no credential rather than "+
			"sending the deployment key to that endpoint. It does NOT enable the anthropic reviewer on its own — "+
			"--anthropic-api-key still selects the adapter; this key only overrides the credential sent")
	planReviewMaxTokens := fs.Int("plan-review-max-tokens",
		envOrInt("FISHHAWKD_PLAN_REVIEW_MAX_TOKENS", 4096),
		"maximum tokens for plan-review agent responses")
	planReviewMaxRetries := fs.Int("plan-review-max-retries",
		envOrInt("FISHHAWKD_PLAN_REVIEW_MAX_RETRIES", 1),
		"retry budget for the reviewers' transient-crash (#620) and structurally-malformed-verdict decode (#901) classes; "+
			"counts retries not attempts (N => N+1 attempts), 0 disables retry (single attempt), unset defaults to 1. "+
			"Honoured by all three reviewer adapters (claudecode, codex, anthropic): the subprocess adapters apply it to "+
			"both the crash-retry and the decode re-roll; the anthropic SDK adapter applies it to the decode re-roll via SetMaxRetries")
	planReviewTimeout := fs.Duration("plan-review-timeout",
		envOrDuration("FISHHAWKD_PLAN_REVIEW_TIMEOUT", defaultPlanReviewTimeout),
		"FLOOR of the size-aware review budget (#747): the minimum per-invocation bound for "+
			"plan-/implement-review agent calls. Preserves the #606 300s floor for small plans; "+
			"larger diffs scale up via --review-budget-per-kb, capped by --review-budget-cap")
	reviewBudgetPerKB := fs.Duration("review-budget-per-kb",
		envOrDuration("FISHHAWKD_REVIEW_BUDGET_PER_KB", planreview.DefaultReviewBudget.PerKB),
		"per-KB allowance added to the review-budget floor per kilobyte of prompt (#747); "+
			"the budget is floor + per_kb*ceil(promptBytes/1024), clamped to [floor, cap]. "+
			"Set to 0 to collapse the budget to a flat floor (today's fixed-timeout behaviour) without a redeploy")
	issueSetResolutionBudget := fs.Duration("issue-set-resolution-budget",
		envOrDuration("FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET", 0),
		"budget for the no-epic campaign source's issue-set dependency resolution (E54.59 / #3113): "+
			"a full ratified grooming order costs one forge round-trip per named item, and before this the "+
			"path had no server-side deadline at all. Unset/0 uses server.DefaultIssueSetResolutionBudget (120s). "+
			"A NEGATIVE value, or one ABOVE server.MaxIssueSetResolutionBudget (10m), REFUSES startup naming "+
			"both numbers — the maximum is what the MCP client's issue-set timeout is pinned above, so the "+
			"client is never what gives up first")
	// A STRING, not envOrInt: envOrInt silently drops a non-integer, and
	// ADR-094 Amendment A5 item 2(b) requires an invalid set value to REFUSE
	// start-up. resolveDefaultHostCapacity parses and range-checks it.
	defaultHostCapacity := fs.String("default-host-capacity",
		envOr("FISHHAWKD_DEFAULT_HOST_CAPACITY", ""),
		"host:<host>:capacity limit when no fresh host-dispatcher heartbeat for the run's exact account "+
			"and the marker's label declares a valid host_capacity (ADR-094 Amendment A5 item 2(b)). "+
			"The governing order is: that declaration, then this value, then 3. Unset uses 3. A value "+
			"outside 1..64, or a non-integer, REFUSES startup. A marker request's own capacity is "+
			"validated but never sizes admission")
	// A STRING for the same reason as --default-host-capacity (ADR-154 D2):
	// resolveDefaultHostImplementLimit parses and range-checks it.
	defaultHostImplementLimit := fs.String("default-host-implement-limit",
		envOr("FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT", ""),
		"host value for local-implement:<host> when no fresh host-dispatcher heartbeat for the run's exact "+
			"account and the marker's label declares a valid host_implement_limit (ADR-154 D2). The governing "+
			"order is: that declaration, then this value, then the workflow's spec value. It only caps "+
			"min(spec value, host value) and never raises a spec value. Unset sets no host fallback. A value "+
			"outside 1..64, or a non-integer, REFUSES startup")
	// Repeatable, and read beside FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS as ONE
	// list (ADR-094 Amendment A6 item 2(b)); resolveDefaultHostGroupLimits
	// parses it and refuses start-up on any invalid entry.
	var defaultHostGroupLimits stringSlice
	fs.Var(&defaultHostGroupLimits, "default-host-group-limit",
		"repeatable <name>=<n>: the limit of host group <name> (verify sizes local-verify:<host>, "+
			"preview-target and any other name size host:<host>:<name>) when no fresh host-dispatcher heartbeat "+
			"for the run's exact account and the marker's label declares a valid host_group_limits entry for it "+
			"(ADR-094 Amendment A6 item 2(b)). The governing order is: that declaration, then this value, then 1. "+
			"Also read from FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS (comma-separated); the flag and the variable form one "+
			"list, so a name in both is a duplicate. A duplicate, reserved (capacity, implement) or invalid name, a "+
			"value outside 1..64, or more than 16 entries REFUSES startup")
	reviewBudgetCap := fs.Duration("review-budget-cap",
		envOrDuration("FISHHAWKD_REVIEW_BUDGET_CAP", planreview.DefaultReviewBudget.Cap),
		"hard ceiling on the size-aware review budget (#747), bounding the worst-case "+
			"synchronous gating wait for a very large diff. A non-positive value disables the ceiling")
	reviewGrounding := fs.Bool("review-grounding",
		envOrBool("FISHHAWKD_REVIEW_GROUNDING", false),
		"ground plan-/implement-review agents against an exported read-only source tree (#2486): "+
			"the reviewer can read and search the repository's tracked files at the reviewed commit to "+
			"confirm diff-invisible facts. OFF by default. #2522 added per-adapter READ BOUNDS, and they "+
			"are NOT equivalent: codex gets OS-enforced deny-by-default confinement via a synthesized "+
			"`confined` permission profile, claude gets a bounded credential-root deny-rule BLOCKLIST "+
			"(defence-in-depth, not confinement — a read outside the named roots is still permitted). "+
			"The default stays OFF because live enforcement of the shipped flag combination is not "+
			"proven at merge; flipping it is a separate follow-up gated on a recorded operator run of "+
			"backend/internal/reviewsandbox/live_confinement_test.go on BOTH adapters. Set "+
			"FISHHAWKD_REVIEW_GROUNDING=true to opt in on a trusted single-tenant host. "+
			"The environment scrub is independent of this flag and always applied")
	reviewerEnvPassthrough := fs.String("reviewer-env-passthrough",
		envOr("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", ""),
		"comma-separated list of EXACT environment variable names appended to each review adapter's "+
			"scrub allow-list (#2486). The escape hatch for a Bedrock/Vertex/proxy deployment whose auth "+
			"vars the minimal allow-list omits; named explicitly, never by prefix. Empty (the default) "+
			"keeps only the built-in allow-list")
	spendAlertMultiple := fs.Float64("spend-alert-multiple",
		envOrFloat("FISHHAWKD_SPEND_ALERT_MULTIPLE", spendalert.DefaultMultiple),
		"warn-only spend-anomaly threshold (#649): the trace handler emits a spend_alert audit "+
			"entry when the current hour's estimated model spend exceeds this multiple of the "+
			"rolling average of prior hours. Never gates a run")
	maxParallelChildren := fs.Int("max-parallel-children",
		envOrInt("FISHHAWKD_MAX_PARALLEL_CHILDREN", 0),
		"global default cap on how many decomposed child runs may dispatch concurrently for a "+
			"single run (E24.6 / #1146). The per-workflow decomposition.max_parallel knob overrides "+
			"it when set. 0 (the default) = unlimited. This resolves and surfaces the cap; concurrency "+
			"enforcement that consumes it lands in E24.3 (#1143)")
	implementModelDefault := fs.String("implement-model-default",
		envOr("FISHHAWKD_IMPLEMENT_MODEL_DEFAULT", ""),
		"deployment default implement model — the lowest rung of the implement-model resolution "+
			"ladder (#1013). Empty (the default) means no deployment default: with no spec executor.model, "+
			"no plan model_recommendation, and no operator override, the resolved model is empty and the "+
			"runner spawns the implement agent on the adapter's built-in default exactly as today")
	implementAllowedModels := fs.String("implement-allowed-models",
		envOr("FISHHAWKD_IMPLEMENT_ALLOWED_MODELS", ""),
		"per-adapter allowed-model policy the approval gate validates the RESOLVED implement model "+
			"against (#1013). Format: `adapter=model1,model2;adapter2=model3`, e.g. "+
			"`claudecode=claude-opus-4-8,claude-sonnet-4-6;codex=gpt-6.2-astra`. Empty (the default) or an "+
			"adapter with no configured set fails OPEN — any model accepted, byte-identical to today")
	planAllowedModels := fs.String("plan-allowed-models",
		envOr("FISHHAWKD_PLAN_ALLOWED_MODELS", ""),
		"per-adapter allowed-model policy the approval gate validates the RESOLVED plan model "+
			"against (#1416), keyed by the plan stage's executor.agent adapter. Same format as "+
			"--implement-allowed-models. Empty (the default) or an adapter with no configured set "+
			"fails OPEN — any model accepted, byte-identical to today")
	reviewAllowedModels := fs.String("review-allowed-models",
		envOr("FISHHAWKD_REVIEW_ALLOWED_MODELS", ""),
		"per-adapter allowed-model policy the approval gate validates the RESOLVED review model "+
			"against (#1416), keyed by each implement-review reviewer provider. Same format as "+
			"--implement-allowed-models. Empty (the default) or a provider with no configured set "+
			"fails OPEN — any model accepted, byte-identical to today")
	budgetTimezone := fs.String("budget-timezone",
		envOr("FISHHAWKD_BUDGET_TIMEZONE", "UTC"),
		"IANA timezone (e.g. America/New_York) the advisory periodic-budget evaluator (#688) "+
			"computes calendar period boundaries in — a weekly budget resets Monday 00:00 in this "+
			"zone, a monthly budget on the 1st. An unresolvable zone name falls back to UTC with a "+
			"WARN at startup rather than failing the boot")
	budgetLimitOverrideUSD := fs.Float64("budget-limit-override-usd",
		envOrFloat("FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD", 0),
		"calibrate the advisory periodic-budget limit (#1371) WITHOUT editing .fishhawk/workflows.yaml "+
			"(a forbidden commit path for the implement stage). When > 0 it replaces the spec budget's "+
			"limit_usd in both the GET /v0/runs/{id}/budget display and the budget_alert path, so a normal "+
			"calibrated week reads a believable fraction. The default 0 means use the spec limit. GLOBAL "+
			"across the run's advisory budgets (the dogfood spec declares exactly one)")
	budgetAckMultiple := fs.Float64("budget-ack-multiple",
		envOrFloat("FISHHAWKD_BUDGET_ACK_MULTIPLE", 2.0),
		"multiple of the (possibly overridden) periodic-budget limit at which the escalating tier ladder "+
			"(#1371) trips ack_required — the rung where a plan approval needs an explicit --ack-budget "+
			"acknowledgment. Default 2.0. A non-positive value falls back to the 2x built-in default")
	budgetPageMultiple := fs.Float64("budget-page-multiple",
		envOrFloat("FISHHAWKD_BUDGET_PAGE_MULTIPLE", 3.0),
		"multiple of the (possibly overridden) periodic-budget limit at which the escalating tier ladder "+
			"(#1371) trips the highest 'page' rung. Default 3.0. A non-positive value, or a value <= the ack "+
			"multiple, falls back to the 3x built-in default so a misconfigured pair never collapses every "+
			"fraction into 'page'")
	modelsRefreshInterval := fs.Duration("models-refresh-interval",
		envOrDuration("FISHHAWKD_MODELS_REFRESH_INTERVAL", 12*time.Hour),
		"how often the live ModelOracle (#1341) re-fetches each provider's /v1/models snapshot "+
			"that backs #1339's model-id validation. The background refresh is best-effort: a failed "+
			"fetch keeps the prior snapshot and decays its freshness, never blocking submits")
	modelsStalenessThreshold := fs.Duration("models-staleness-threshold",
		envOrDuration("FISHHAWKD_MODELS_STALENESS_THRESHOLD", 24*time.Hour),
		"how old a provider's last SUCCESSFUL /v1/models fetch may be before the ModelOracle "+
			"snapshot is treated as stale (#1341). A stale snapshot fails open (model_unverifiable "+
			"warning, accept) rather than rejecting — absence from a stale list cannot authoritatively reject")
	if err := fs.Parse(args); err != nil {
		return exitFailure
	}

	logger := newLogger(logSink)

	// Scheduler flags (E79.1 / #3725). Validated whether or not
	// --enable-scheduler is set, and FIRST, before anything dials a database:
	// a typo in either must fail startup loudly rather than silently start
	// runs on a runner kind nobody chose, or quietly drop a repository from
	// the scan.
	if err := validateSchedulerRunnerKind(*schedulerRunnerKind); err != nil {
		logger.Error("invalid --scheduler-runner-kind", slog.String("error", err.Error()))
		return exitFailure
	}
	// Auto-start runner kind (#4525), validated with the scheduler flags and
	// for the same reason: a typo must fail startup, not silently mint runs
	// on a kind nobody chose.
	if err := validateAutoStartRunnerKind(*autoStartRunnerKind); err != nil {
		logger.Error("invalid --auto-start-runner-kind", slog.String("error", err.Error()))
		return exitFailure
	}
	schedRepos, err := parseSchedulerRepos(*schedulerRepos)
	if err != nil {
		logger.Error("invalid --scheduler-repos", slog.String("error", err.Error()))
		return exitFailure
	}
	specProvisionerRepos, specProvisionerErr := parseSchedulerRepos(*acceptanceSpecProvisionerRepos)
	if specProvisionerErr != nil {
		logger.Error("invalid --acceptance-spec-provisioner-repos", slog.String("error", specProvisionerErr.Error()))
		return exitFailure
	}
	// Ops monitor flags (E85.1 / #4142), validated only when the monitor is
	// enabled and before anything dials a database: a misconfigured monitor
	// the operator turned on fails startup loudly rather than silently
	// watching the wrong volume or posting nowhere.
	opsMonitorConf, err := resolveOpsMonitorConfig(*enableOpsMonitor, opsMonitorFlagSet, os.Getenv)
	if err != nil {
		logger.Error("invalid ops monitor configuration", slog.String("error", err.Error()))
		return exitFailure
	}

	// Alert ingress (E35.4 / #1601, ADR-053). Resolved FIRST, before anything
	// dials a database, like the scheduler flags: a malformed sources file,
	// an unknown key, an unset or short secret, or an out-of-range replay
	// window must fail startup loudly rather than boot an ingress that
	// answers 503 or verifies against the wrong secret.
	alertCfg, err := resolveAlertTriggerConfig(*alertSourcesFile, *alertReplayWindow, os.Getenv)
	if err != nil {
		logger.Error("invalid alert trigger configuration", slog.String("error", err.Error()))
		return exitFailure
	}

	// Merge-candidate verdict transfer (E87.2 / #4293). Resolved before
	// anything dials a database: a typo must refuse startup, never fall back
	// to a mode the operator did not choose.
	transferCfg, err := resolveMergeCandidateTransferConfig(*mergeCandidateTransfer)
	if err != nil {
		logger.Error("invalid merge-candidate transfer configuration", slog.String("error", err.Error()))
		return exitFailure
	}

	// ADR-112 R3 approval wait (#4632). Resolved before anything dials a
	// database, on the transfer flag's precedent: a typo or a non-positive
	// window refuses startup rather than falling back to the default.
	approvalWait, err := resolveMergeQueueApprovalWait(*mergeQueueApprovalWait)
	if err != nil {
		logger.Error("invalid merge-queue approval wait", slog.String("error", err.Error()))
		return exitFailure
	}
	// docs/adr/112 A3.2 merge-gate window (#4780), resolved the same way:
	// empty is the approval wait; anything else must be a positive duration.
	gateWait, err := resolveMergeQueueGateWait(*mergeQueueGateWait, approvalWait)
	if err != nil {
		logger.Error("invalid merge-queue gate wait", slog.String("error", err.Error()))
		return exitFailure
	}

	// ADR-156 merge-window bounds (#5753, X4), resolved before any database
	// dial: a typo or a non-positive bound refuses startup.
	windowWaitBound, err := resolveMergeWindowBound("--merge-window-wait-bound", "FISHHAWKD_MERGE_WINDOW_WAIT_BOUND", *mergeWindowWaitBound)
	if err != nil {
		logger.Error("invalid merge-window wait bound", slog.String("error", err.Error()))
		return exitFailure
	}
	windowOpenBound, err := resolveMergeWindowBound("--merge-window-open-bound", "FISHHAWKD_MERGE_WINDOW_OPEN_BOUND", *mergeWindowOpenBound)
	if err != nil {
		logger.Error("invalid merge-window open bound", slog.String("error", err.Error()))
		return exitFailure
	}
	// ADR-151 D5 watch all-stop expiry bound (#6185), resolved before any
	// database dial: an unparseable or non-positive bound refuses startup
	// naming the flag, the env var and the value; never a silent default.
	if _, err := watchAllStopMaxExpiry.Resolve(); err != nil {
		logger.Error("invalid watch all-stop max expiry", slog.String("error", err.Error()))
		return exitFailure
	}

	// OAuth token-mint authz minimum (E39.3 / #1708). Fail closed on an
	// unrecognized tier rather than silently defaulting — a typo must not
	// under-gate the mint endpoint.
	operatorMinPerm, permOK := identity.ParsePermission(*operatorMinPermission)
	if !permOK {
		logger.Error("invalid --operator-min-permission",
			slog.String("got", *operatorMinPermission),
			slog.String("expected", "none|read|triage|write|maintain|admin"))
		return exitFailure
	}

	// MCP route mode (ADR-076 / #2390). Fail closed on an unrecognized
	// value rather than silently degrading: an operator who typed
	// --mcp-route=disabled expecting the route gone must be told, not
	// served the route because the string wasn't exactly "off".
	mcpRouteMode, err := resolveMCPRouteMode(*mcpRoute)
	if err != nil {
		logger.Error("invalid --mcp-route", slog.String("error", err.Error()))
		return exitFailure
	}

	// OAuth AS issuer + resource (ADR-076 slice 3, #2436). Both fail LOUD on a
	// non-empty invalid value rather than silently disabling: an operator who
	// configured an issuer expecting the AS to serve must be told. Empty issuer
	// leaves the AS off.
	oauthIssuerResolved, err := resolveOAuthIssuer(*oauthIssuer)
	if err != nil {
		logger.Error("invalid --oauth-issuer", slog.String("error", err.Error()))
		return exitFailure
	}
	oauthResourceResolved, err := resolveOAuthResource(*oauthResource)
	if err != nil {
		logger.Error("invalid --oauth-resource", slog.String("error", err.Error()))
		return exitFailure
	}

	// Issue-set resolution budget (E54.59 / #3113). Fail closed on BOTH
	// out-of-range directions rather than silently substituting a value: an
	// operator who configured a budget expecting it to be honoured must be
	// TOLD it is not. The over-maximum refusal names both numbers because the
	// maximum is not arbitrary — server.MaxIssueSetResolutionBudget is what the
	// MCP client's issue-set http.Client timeout is set above, so a budget
	// beyond it would put the client back in the position of being what gives
	// up first, which is exactly #3113's defect. The read site clamps too
	// (server.issueSetResolutionBudget), so the invariant holds however a
	// Config was built; this refusal is what keeps the clamp from being silent.
	if err := validateIssueSetResolutionBudget(*issueSetResolutionBudget); err != nil {
		logger.Error("invalid --issue-set-resolution-budget", slog.String("error", err.Error()))
		return exitFailure
	}

	// Default host capacity (ADR-094 Amendment A5 item 2(b)). Refuse rather
	// than fall back: an operator who set a value expecting it to size
	// host:<host>:capacity must be told it is not honoured. Validated before
	// the database pool opens, so a typo costs no connection.
	defaultHostCapacityResolved, err := resolveDefaultHostCapacity(*defaultHostCapacity)
	if err != nil {
		logger.Error("invalid --default-host-capacity", slog.String("error", err.Error()))
		return exitFailure
	}
	if defaultHostCapacityResolved > 0 {
		logger.Info("fishhawkd default host capacity",
			slog.Int("default_host_capacity", defaultHostCapacityResolved),
			slog.String("ref", "ADR-094 A5"))
	} else {
		logger.Info("fishhawkd default host capacity unset; an undeclared host governs at the built-in default",
			slog.Int("default_host_capacity", concurrency.DefaultHostCapacity),
			slog.String("ref", "ADR-094 A5"))
	}

	// Default host group limits (ADR-094 Amendment A6 item 2(b)). Refuse
	// rather than fall back, as --default-host-capacity does, and before the
	// database pool opens.
	defaultHostGroupLimitsResolved, err := resolveDefaultHostGroupLimits(os.Getenv("FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS"), defaultHostGroupLimits)
	if err != nil {
		logger.Error("invalid --default-host-group-limit", slog.String("error", err.Error()))
		return exitFailure
	}
	if len(defaultHostGroupLimitsResolved) > 0 {
		logger.Info("fishhawkd default host group limits",
			slog.Any("default_host_group_limits", defaultHostGroupLimitsResolved),
			slog.String("ref", "ADR-094 A6"))
	} else {
		logger.Info("fishhawkd default host group limits unset; an undeclared host group governs at the built-in 1",
			slog.String("default_host_group_limits", "unset"),
			slog.String("ref", "ADR-094 A6"))
	}

	// Default host implement limit (ADR-154 D2). Refuse rather than fall
	// back, as --default-host-capacity does, and before the database pool
	// opens, so a typo costs no connection.
	defaultHostImplementLimitResolved, err := resolveDefaultHostImplementLimit(*defaultHostImplementLimit)
	if err != nil {
		logger.Error("invalid --default-host-implement-limit", slog.String("error", err.Error()))
		return exitFailure
	}
	if defaultHostImplementLimitResolved > 0 {
		logger.Info("fishhawkd default host implement limit",
			slog.Int("default_host_implement_limit", defaultHostImplementLimitResolved),
			slog.String("ref", "ADR-154 D2"))
	} else {
		logger.Info("fishhawkd default host implement limit unset; an undeclared host leaves local-implement at the spec value",
			slog.String("ref", "ADR-154 D2"))
	}

	// E75.5 / #3733 divergence threshold. DISABLED unless
	// FISHHAWKD_PRECEDENT_DIVERGENCE_ENABLED is set; a malformed knob REFUSES
	// startup rather than silently falling back (envOr*'s posture), because a
	// silently-defaulted threshold is a permissive one nobody chose.
	divergenceConfig, err := divergenceConfigFromEnv(os.Getenv)
	if err != nil {
		logger.Error("invalid FISHHAWKD_PRECEDENT_DIVERGENCE_* configuration", slog.String("error", err.Error()))
		return exitFailure
	}

	// Warn when an operator .env / flag override drops the plan-review
	// timeout below the #606 code default (300s) — a value that risks
	// timing out review of large standard_v1 plans, silently defeating the
	// raise. Surfaced at startup so the drift is no longer invisible (#664).
	if planReviewTimeoutBelowDefault(*planReviewTimeout) {
		logger.Warn("FISHHAWKD_PLAN_REVIEW_TIMEOUT is below the recommended floor; large standard_v1 plans may time out",
			slog.Duration("configured", *planReviewTimeout),
			slog.Duration("recommended_floor", defaultPlanReviewTimeout),
			slog.String("ref", "#606"))
	}
	logger.Info("plan coercion registry", slog.String("summary", plan.CoercionRegistrySummary()))

	budgetLocation := resolveBudgetLocation(*budgetTimezone, logger)

	// Size-aware review budget (#747): the plan-review timeout is the FLOOR,
	// per-KB scales it up with prompt size, and the cap bounds the worst case.
	// The per-adapter Config.Timeout below stays as the no-deadline fallback
	// for callers that set no context deadline; the server's call sites apply
	// this budget as the effective deadline.
	reviewBudget := planreview.ReviewBudget{
		Floor: *planReviewTimeout,
		PerKB: *reviewBudgetPerKB,
		Cap:   *reviewBudgetCap,
	}
	logger.Info("review budget resolved",
		slog.Duration("floor", reviewBudget.Floor),
		slog.Duration("per_kb", reviewBudget.PerKB),
		slog.Duration("cap", reviewBudget.Cap),
		slog.String("ref", "#747"))

	// Live ModelOracle (#1341): the per-provider /v1/models cache that activates
	// #1339's model-id validation. Providers are registered only for present API
	// keys (absent key => unregistered => Snapshot ok=false => fail-open), keyed
	// under the existing "claudecode"/"codex" strings. The background refresh
	// goroutine is started after the signal context is created, below.
	modelProviders := buildModelProviders(*anthropicAPIKey, *openAIAPIKey)
	// The anthropic reviewer provider key is wired to a snapshot here (#3578):
	// aliased to claudecode in the single-cell posture, or a separate
	// region-endpoint fetcher when FISHHAWKD_MODEL_BASE_URL is set.
	modelOracle := newModelOracle(modelProviders, *modelBaseURL, *modelAPIKey, *modelsStalenessThreshold, logger)

	if err := server.CheckWebDir(*webDir); err != nil {
		logger.Error("--web-dir can't be served", slog.String("error", err.Error()))
		return 1
	}
	cfg := server.Config{Addr: *addr, StartNonce: *startNonce, Logger: logger, ExternalURL: *externalURL, WebDir: *webDir, SpendAlertMultiple: *spendAlertMultiple, BudgetLocation: budgetLocation, BudgetLimitOverrideUSD: *budgetLimitOverrideUSD, BudgetAckMultiple: *budgetAckMultiple, BudgetPageMultiple: *budgetPageMultiple, ReviewBudget: reviewBudget, MaxParallelChildren: *maxParallelChildren, ImplementModelDefault: *implementModelDefault, ImplementAllowedModels: server.ParseAllowedModels(*implementAllowedModels), PlanAllowedModels: server.ParseAllowedModels(*planAllowedModels), ReviewAllowedModels: server.ParseAllowedModels(*reviewAllowedModels), ReviewResolution: *reviewResolution, ModelOracle: modelOracle, MCPRoute: mcpRouteMode, IssueSetResolutionBudget: *issueSetResolutionBudget}
	cfg.DivergenceConfig = divergenceConfig
	cfg.DefaultHostCapacity = defaultHostCapacityResolved
	cfg.DefaultHostImplementLimit = defaultHostImplementLimitResolved
	cfg.DefaultHostGroupLimits = defaultHostGroupLimitsResolved
	// server.New logs the boot attribution: a WARN naming a non-shadow mode
	// and, outside off, a WARN per missing git / go binary.
	cfg.MergeCandidateTransfer = transferCfg
	cfg.MergeQueueApprovalWait = approvalWait
	cfg.MergeQueueGateWait = gateWait
	cfg.MergeWindowWaitBound = windowWaitBound
	cfg.MergeWindowOpenBound = windowOpenBound
	watchAllStopMaxExpiry.Apply(&cfg)
	cfg.AcceptanceSpecProvisionerRepos = specProvisionerRepos

	// Wire the MCP tool registry into the /mcp route (ADR-076 / #2390). The
	// route takes a FACTORY rather than importing mcpserver itself: an import
	// edge from internal/server to internal/mcpserver would close a cycle in
	// mcpserver's own test binary, whose in-package tests drive a real
	// server.New. This command already imports both, so it is the natural
	// place to join them — and mcpserver.NewServer stays the single
	// tool-registration path for both the stdio binary and the route.
	// HTTPTransport:true is set on the route's Config because /mcp serves the
	// tool registry over an HTTP transport: fishhawkd is a long-lived daemon, so
	// its process cwd can never be a caller's intended checkout. The flag makes
	// the runner-spawning verbs refuse an omitted or relative working_dir and
	// require an absolute path instead (#2479). The Config build is extracted so
	// the wiring is directly assertable — mcpserver.NewServer returns an opaque
	// *mcp.Server, so pinning the route is built in HTTP posture requires
	// asserting on the Config the factory constructs.
	cfg.MCPServerFactory = func(backendURL, apiToken string) *mcp.Server {
		return mcpserver.NewServer(mcpRouteServerConfig(backendURL, apiToken, *mcpAllowedRoots))
	}

	// OAuth token-login wiring (E39.3 / #1708). The client_id the discovery
	// endpoint advertises is the SAME --oauth-client-id the browser sign-in
	// flow uses; OperatorRepo + OperatorMinPermission gate the mint; the
	// OperatorDefaultScopes ceiling reuses the exact set `fishhawkd token
	// issue` applies so both mint paths cap scopes identically. The
	// IdentityProvider itself is config-gated below (resolveIdentityProvider).
	cfg.OAuthClientID = *oauthClientID
	cfg.OperatorRepo = *operatorRepo
	cfg.OperatorMinPermission = operatorMinPerm
	cfg.OperatorDefaultScopes = operatorDefaultScopes

	// OAuth 2.1 authorization server (ADR-076 slice 3, #2436). Issuer/resource
	// are validated above; the store + a single long-lived CIMD Fetcher are
	// constructed WHENEVER an issuer is configured (see the pool block below),
	// so the nil-Fetcher misconfigured verdict is unreachable in production —
	// the server-side nil-Fetcher guard exists purely as an embedder check.
	cfg.OAuthASIssuer = oauthIssuerResolved
	cfg.OAuthASResource = oauthResourceResolved
	cfg.OAuthCodeTTL = *oauthCodeTTL
	cfg.OAuthAccessTokenTTL = *oauthAccessTokenTTL
	cfg.OAuthRefreshTokenTTL = *oauthRefreshTokenTTL
	cfg.OAuthCIMDFetcher = newOAuthCIMDFetcher(oauthIssuerResolved)
	cfg.OAuthCIMDRateBurst = *oauthLimiterFlags.rateBurst
	cfg.OAuthCIMDRateInterval = *oauthLimiterFlags.rateInterval
	cfg.OAuthCIMDGlobalRateBurst = *oauthLimiterFlags.globalRateBurst
	cfg.OAuthCIMDGlobalRateInterval = *oauthLimiterFlags.globalRateInterval
	cfg.OAuthASRequireLoopback = *oauthLimiterFlags.requireLoopback

	// Plan-review agent wiring. Resolved by a pure helper so the selection seam
	// (which adapters the flags configure) is unit-testable without booting a
	// server. A region-scoped cell with incompletely-configured in-region
	// inference and a reviewer configured returns a fail-closed error here
	// (#2107): the process MUST refuse to boot rather than run a reviewer that
	// would egress residency-sensitive review text outside the region, so the
	// error is consumed into exitFailure and never discarded.
	planReviewers, err := resolvePlanReviewers(planReviewerOptions{
		anthropicAPIKey:           *anthropicAPIKey,
		planReviewModel:           *planReviewModel,
		enableLocalClaudeReviewer: *enableLocalClaudeReviewer,
		localClaudeBinary:         *localClaudeBinary,
		localClaudeModel:          *localClaudeModel,
		enableCodexReviewer:       *enableCodexReviewer,
		codexBinary:               *codexBinary,
		codexModel:                *codexModel,
		codexEffort:               *codexEffort,
		openAIAPIKey:              *openAIAPIKey,
		enableAntigravityReviewer: *enableAntigravityReviewer,
		antigravityBinary:         *antigravityBinary,
		antigravityModel:          *antigravityModel,
		antigravityEffort:         *antigravityEffort,
		geminiAPIKey:              *geminiAPIKey,
		planReviewMaxTokens:       *planReviewMaxTokens,
		planReviewMaxRetries:      *planReviewMaxRetries,
		planReviewTimeout:         *planReviewTimeout,
		reviewerEnvPassthrough:    parseReviewerEnvPassthrough(*reviewerEnvPassthrough),
		modelBaseURL:              *modelBaseURL,
		modelAPIKey:               *modelAPIKey,
		homeRegion:                *homeRegion,
		// The oracle is constructed above (newModelOracle), so ordering holds.
		// For() consults it to reject a reviewer naming a model absent from a
		// fresh snapshot — including the deployment DEFAULT the spec omitted,
		// which ValidateModels skips (#3578).
		modelOracle: modelOracle,
	}, logger)
	if err != nil {
		logger.Error("plan-review configuration refused startup", slog.String("error", err.Error()), slog.String("ref", "#2107"))
		return exitFailure
	}
	cfg.PlanReviewers = planReviewers

	// Review grounding (#2486): grounding is OFF unless FISHHAWKD_REVIEW_GROUNDING
	// is true. It still ships DORMANT after #2522 added the per-adapter read
	// bounds: codex is genuinely confined (OS-enforced allowlist), claude only
	// gets a bounded credential-root blocklist, and the live denial behaviour of
	// the shipped flag combination is UNPROVEN at merge (the opt-in harness in
	// backend/internal/reviewsandbox measures it). So enabling it stays an
	// explicit operator choice for a trusted single-tenant host, not a default
	// posture, and the flip is a separate operator-gated follow-up. The
	// environment scrub is NOT gated on this flag and always applies.
	// The passthrough list is also carried on the
	// server config so the grounding-side wiring and the adapter-side scrub read
	// the same operator input.
	cfg.ReviewGroundingDisabled = !*reviewGrounding
	cfg.ReviewerEnvPassthrough = parseReviewerEnvPassthrough(*reviewerEnvPassthrough)
	// Log the RESOLVED config fields (not the raw flags) so the real runServe
	// handoff is observable end to end: a serve-driven test reads this line, so
	// deleting either assignment above changes the logged value and fails that
	// test rather than leaving the mirror-only unit test green (#2486 fix-up).
	logger.Info("review grounding configured",
		slog.Bool("disabled", cfg.ReviewGroundingDisabled),
		slog.Int("env_passthrough", len(cfg.ReviewerEnvPassthrough)),
		slog.String("ref", "#2486"))

	// Refinement drafting agent (E34.2 / #1593). Reuses the local-claude
	// reviewer options: when the local claude adapter is configured, the E34.1
	// Drafter runs over the same claudecode client + the default work-management
	// conventions. Nil when unconfigured — the agent-backed gate arms
	// (create-session, brief-amendment) then degrade to 503 while GET / direct
	// edit / decision keep working. The Postgres RefinementRepo is wired in the
	// DB block below (always-on, mirroring CampaignRepo).
	cfg.RefinementDrafter = resolveRefinementDrafter(planReviewerOptions{
		enableLocalClaudeReviewer: *enableLocalClaudeReviewer,
		localClaudeBinary:         *localClaudeBinary,
		localClaudeModel:          *localClaudeModel,
	}, logger)

	// Wire the run repository when a DB URL is supplied. Without
	// one the server still boots — /healthz works and any
	// repository-dependent handler returns 503 — so operators can
	// smoke-test a deploy before pointing it at production data.
	var pool *pgxpool.Pool
	// accountQueries stays a literal nil interface without a pool (never a
	// typed-nil *accountdb.Queries, which would read as "configured" to
	// resolveRegionPin's q == nil check).
	var accountQueries account.RegionPinnerQueries
	// endpointResolver reads installations.forge_base_url / oauth_base_url for
	// per-installation (Mode 2) endpoint routing (E44.2 #1826, E44.16 #2094).
	// Constructed once when a pool exists and SHARED by every per-installation
	// forge consumer (App mint, githubclient REST, gitlab forge) via
	// installationBaseURLResolver; a nil pool leaves it nil so every consumer
	// keeps its deployment default byte-identical.
	var endpointResolver *account.EndpointResolver
	// gitlabProjects authorizes a GitLab webhook payload's project against the
	// registered installations before the dispatcher performs any forge call
	// (E45.22 / #2043). It stays a literal nil interface without a pool, which
	// the dispatcher FAILS CLOSED on: no database means no registry means no
	// GitLab run creation.
	var gitlabProjects webhook.GitLabProjectAuthorizer
	// captainRequestEvaluator is the captain-request retirement evaluator
	// (ADR-159 D4, #5935), built in the DB block below on the ONE
	// captainRequestDesk; nil without a pool, which leaves the sweeper unstarted.
	var captainRequestEvaluator *captainrequest.Evaluator
	if *dbURL != "" {
		var err error
		pool, err = pgxpool.New(context.Background(), *dbURL)
		if err != nil {
			logger.Error("db pool create failed", slog.String("error", err.Error()))
			return exitFailure
		}
		defer pool.Close()
		// GET /readyz pings through the pool (#5224 G7); without this line
		// /readyz answers 503 not_configured on a database-backed daemon.
		cfg.DBPing = pool.Ping
		cfg.RunRepo = runpkg.NewPostgresRepository(pool)
		// Local stage concurrency groups (#3964 / ADR-087): the host-dispatch
		// marker's slot store. Dropping this line reverts the marker to a bare
		// CAS (no queue) without touching any other surface.
		cfg.Concurrency = concurrency.NewPostgresStore(pool)
		// ADR-097 D2/D6 specialist jobs (#4300): the /v0/specialist-jobs
		// store. Dropping this line answers those routes 503 and changes no
		// other surface.
		cfg.SpecialistJobs = specialistjob.NewStore(pool)
		// ADR-092 held-pass queue (#4200): serializes merge-candidate verify
		// passes per base. Dropping this line reverts to ADR-090's
		// start-immediately behaviour without touching any other surface.
		// ADR-150 speculative train (#5648): the production InvalidationHook
		// appends merge_queue_candidate_invalidated on each invalidated
		// candidate's run chain inside the invalidating transaction and
		// publishes its branch to the pending set the train sweep drains.
		cfg.TrainPending = server.NewTrainPendingSet()
		cfg.MergeQueue = mergequeue.NewPostgresStore(pool, mergequeue.WithInvalidationHook(server.NewTrainInvalidationHook(cfg.TrainPending)))
		cfg.CampaignRepo = campaign.NewPostgresRepository(pool)
		// Monotone campaign dependency refresh (E86.47 / #4358): status polls
		// and item starts re-read tracker edges for unstarted members and ADD
		// newly observed ones. Setting this false disables every refresh read
		// and write without a revert. Pinned by
		// TestServeGo_EnablesCampaignDependencyRefresh.
		cfg.CampaignDependencyRefresh = true
		cfg.SigningRepo = signing.NewPostgresRepository(pool)
		auditRepo, err := newAuditRepository(pool, logger)
		if err != nil {
			logger.Error("audit repository wiring failed", slog.String("error", err.Error()))
			return exitFailure
		}
		cfg.AuditRepo = auditRepo
		// The ADR-151 D3 / #5716 repository audit feed behind the watch
		// events read. Pinned by TestServeGo_WiresWatchEventsAuditFeed.
		cfg.AuditFeed = audit.NewRepositoryFeedReader(pool)
		// The #6019 ascending sequence-cursor system read behind the watch
		// act-notice sweep (audit README "Sequence read"). Pinned by
		// TestServeGo_StartsWatchActNoticeSweep.
		cfg.AuditSequence = audit.NewSequenceReader(pool)
		// The E75.6 / #3734 digest reads (GET /v0/digest, POST
		// /v0/digest/mark-read): the watermark + chain store and the same
		// decision_index store newAuditRepository projects into.
		cfg.DigestStore = digest.NewStore(pool)
		cfg.DigestIndex = decisionindex.NewStore(pool)
		// The E76.2 / #3765 captain record (GET /v0/captain + the five POST
		// verbs): the chain is the sole authority, so the store needs only
		// the pool — no derived table.
		cfg.CaptainStore = captain.NewStore(pool)
		// The ADR-151 D5 / #5710 repository all stop record: like the
		// captain record the chain is the sole authority (no table, no
		// migration), so the store needs only the pool.
		cfg.AllStopStore = allstop.NewStore(pool)
		cfg.WatchSeatRepo = watchseat.NewPostgresRepository(pool) // ADR-151 D1/D2, E116.2 / #5711
		// The E81.1 / #3771 user-report cursor store the comms role's gather
		// reads and its apply advances (#4012). Dropping this ONE line is the
		// partial rollback: the comms scan is then unwired and no other
		// surface changes.
		cfg.UserReportCursors = userreport.NewStore(pool)
		// The E77.3 / #3737 crew-message surface (the five /v0/crew-messages
		// routes). Dropping this ONE line is the partial rollback ADR-081's
		// Consequences name: every crew-message endpoint then answers 503
		// crew_message_unconfigured and no other surface changes.
		cfg.CrewMailbox = crewmessage.NewMailbox(pool, crewmessage.DefaultRoundBound)
		// The E77.5 / #3739 consult responder registry, carrying the E77.8
		// (#3742) historian — the FIRST and ONLY registered responder
		// (ADR-081 rule 8). It reads the SAME decision index the indexing
		// audit decorator writes through, so a consult sees the rows the live
		// writer just wrote. Dropping this ONE call (restoring
		// NewCrewResponderRegistry(nil)) is the partial rollback: every
		// response_required consult then fails the send 422
		// crew_responder_unavailable, the exact pre-#3742 behaviour, with no
		// other surface affected.
		crewResponders, err := crewResponderRegistry(decisionindex.NewStore(pool))
		if err != nil {
			logger.Error("crew responder registry refused startup", slog.String("error", err.Error()))
			return exitFailure
		}
		cfg.CrewResponders = crewResponders
		// E76.5 / #3768 delegation confirmation on handover: chain-only like
		// the captain record, and its Append takes the captain record's lock.
		cfg.DelegationConfirmStore = delegationconfirm.NewStore(pool)
		cfg.ApprovalRepo = approval.NewPostgresRepository(pool)
		cfg.ArtifactRepo = artifact.NewPostgresRepository(pool)
		// GET /v0/precedent's read surface (E75.3 / #3731). The SAME store the
		// indexing audit decorator above writes through, so a query reads the
		// rows the live writer just wrote. Dropping this ONE line is the
		// partial rollback: the endpoint then answers 503
		// precedent_unconfigured and every other surface is unchanged.
		cfg.PrecedentIndex = decisionindex.NewStore(pool)
		// Dev-only seeded-fixture applier (E72.2 / #3326). Bound to the
		// Postgres repositories just wired — cfg.RunRepo is the concrete
		// run.Repository, which satisfies devfixtures.RunStore directly.
		// Non-nil Config.DevFixtures is what REGISTERS the /v0/dev routes.
		if *devFixtures {
			cfg.DevFixtures = devfixtures.NewApplier(devfixtures.Deps{
				Runs:      cfg.RunRepo,
				Artifacts: cfg.ArtifactRepo,
				Audit:     cfg.AuditRepo,
				Approvals: cfg.ApprovalRepo,
				Now:       time.Now,
			})
			logger.Warn("dev fixtures surface ENABLED: GET/POST /v0/dev/fixtures and POST /v0/dev/sign are registered (dev-only, loopback-only peers)")
		}
		cfg.StageCheckRepo = stagecheck.NewPostgresRepository(pool)
		cfg.APITokenRepo = apitoken.NewPostgresRepository(pool)
		cfg.MCPTokenRepo = mcptoken.NewPostgresRepository(pool)
		cfg.ScopeAmendmentRepo = scopeamendment.NewPostgresRepository(pool)
		// #4127: lapse a still-undecided amendment when its stage succeeds /
		// is cancelled / superseded or its run succeeds / is cancelled (a
		// failed stage or run keeps it pending). InstallLapseHooks WARNs
		// when either repository lacks the capability.
		scopeamendment.InstallLapseHooks(cfg.RunRepo, cfg.ScopeAmendmentRepo, logger)
		// ADR-159 D4 captain-request retirement (#5935). ONE Desk per process:
		// the captain-request routes (#5934) reuse captainRequestDesk, because a
		// second Desk would fire no request_closed cascade. NewEvaluator installs
		// that cascade on the Desk; InstallRetirementHooks APPENDS the run
		// observer (the lapse hook above keeps the Set slot and fires first) and
		// installs the campaign observer; the server notifies the evaluator after
		// each merge-evidence append. The sweeper starts beside the tickers.
		captainRequestDesk := captainrequest.NewDesk(pool, captainrequest.Options{})
		captainRequestEvaluator = captainrequest.NewEvaluator(captainRequestDesk, captainrequest.EvaluatorOptions{Logger: logger})
		captainrequest.InstallRetirementHooks(cfg.RunRepo, cfg.CampaignRepo, captainRequestEvaluator, logger)
		cfg.CaptainRequestRetirer = captainRequestEvaluator
		// The captain-request routes (#5934) serve on the SAME Desk.
		cfg.CaptainRequestDesk = captainRequestDesk
		cfg.ConcernRepo = concern.NewPostgresRepository(pool)
		// Host-dispatcher heartbeats (#5489): POST /v0/host-dispatchers/heartbeat
		// writes, the campaign status awaiting block reads. Nil (no pool) keeps
		// the endpoint 503 and the awaiting block on its legacy classification.
		cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
		cfg.RefinementRepo = resolveRefinementRepo(pool)
		cfg.AuthRepo = authpkg.NewPostgresRepository(pool)
		// OAuth AS credential store (ADR-076 slice 3, #2436). Wired whenever a
		// pool exists; the AS is enabled only when an issuer is ALSO configured
		// (resolveOAuthASState folds store + fetcher into the enabled predicate).
		cfg.OAuthStore = oauthstore.NewPostgresRepository(pool)
		// Account-role reader for the handler-authz write tiers (ADR-057 /
		// E44.5, #1829). Nil pool leaves cfg.AccountRoles nil (untenanted-allow
		// — role-bounding skipped), mirroring AuthMembership's nil-pool posture.
		cfg.AccountRoles = account.NewStore(accountdb.New(pool))
		accountQueries = accountdb.New(pool)
		endpointResolver = account.NewEndpointResolver(accountdb.New(pool))
		gitlabProjects = gitLabProjectRegistry{q: accountdb.New(pool)}
		logger.Info("repositories configured (run + signing + audit + approval + artifact + stagecheck + apitoken + auth + account-roles)", slog.String("driver", "postgres"))
	} else {
		logger.Warn("FISHHAWKD_DATABASE_URL not set; /v0/runs and /v0/runs/{id}/signing-key endpoints will respond 503")
	}

	// Dispatch watchdog capability pre-check (#2744). The watchdog measures its
	// deadline from stages.dispatched_at through the narrow
	// run.DispatchLivenessLister capability; the heartbeat-defeatable
	// Stage.UpdatedAt fallback is deliberately gone. FAIL CLOSED at startup when
	// the watchdog is enabled but the configured RunRepo cannot supply that
	// signal (a nil repo, or a non-Postgres one that lacks the capability):
	// refuse to boot rather than run a silently-degraded or never-firing
	// watchdog. This is the machine-enforced form of the #2744 sign-off.
	if *enableDispatchWatchdog {
		if err := dispatchWatchdogCapabilityError(cfg.RunRepo); err != nil {
			logger.Error("dispatch watchdog capability pre-check refused startup", slog.String("error", err.Error()))
			return exitFailure
		}
	}

	// Stall watch config pre-check (#5497): a degenerate threshold, interval
	// or lookback refuses to boot rather than run a never- or always-firing
	// watch.
	if *enableStallWatch {
		if err := stallWatchConfigError(*stallWatchThreshold, *stallWatchInterval, *stallWatchLookback); err != nil {
			logger.Error("stall watch config pre-check refused startup", slog.String("error", err.Error()))
			return exitFailure
		}
	}

	// Single-tenant profile bootstrap (ADR-057 Mode 1, E44.9 / #1833). Runs
	// BEFORE the membership resolver is built (and before the server starts
	// serving) so a self-hosted deployment has its one implicit admitting
	// account in place by the time the first sign-in arrives — without it, the
	// resolver denies every sign-in because no accounts row matches.
	//
	// Fail closed on EVERY branch: a partially-configured profile (any
	// --single-tenant-* flag with the key empty), an invalid
	// provider/granularity/role, a configured profile with no database, or a
	// write error all abort startup. Booting into a deployment nobody can sign
	// in to, with nothing saying why, is the failure this exists to prevent.
	// An unconfigured profile skips the bootstrap entirely — hosted
	// multi-tenant behavior is unchanged.
	var singleTenantQueries account.SingleTenantQueries
	if pool != nil {
		singleTenantQueries = accountdb.New(pool)
	}
	// Build the profile ONCE from the flags, so the bootstrap and the diagnostic
	// cfg.SingleTenantProfile (read only on the login gate's no-admitting-account
	// denial log, #2468) can never describe different profiles.
	singleTenantProfile := account.SingleTenantConfig{
		Provider:     *singleTenantProvider,
		AccountKey:   *singleTenantAccountKey,
		DisplayName:  *singleTenantDisplayName,
		Granularity:  *singleTenantGranularity,
		AutoJoinRole: *singleTenantAutoJoinRole,
	}
	if _, bootstrapped, err := account.EnsureSingleTenantAccount(context.Background(), singleTenantQueries,
		singleTenantProfile, logger); err != nil {
		logger.Error("single-tenant profile bootstrap failed", slog.String("error", err.Error()))
		return exitFailure
	} else if !bootstrapped {
		logger.Info("single-tenant profile not configured; running hosted multi-tenant (sign-in admits only against existing accounts rows)",
			slog.String("ref", "#1833"))
	}
	// Diagnostic-only (#2468): the login gate reads this to NAME the configured
	// profile in the no-admitting-account denial log. cfg is declared at the
	// server.Config literal ~200 lines above; assign the same value the bootstrap
	// saw. Never an admission input.
	cfg.SingleTenantProfile = singleTenantProfile

	// Regional handoff surface (ADR-062, E44.7 / #1831). Constructed only when
	// the cell's own region, the shared secret, AND a database are all present;
	// anything less leaves the pair zero, which is the fail-closed posture.
	cfg.HandoffSecret, cfg.RegionPinner = resolveRegionPin(regionPinOptions{
		homeRegion:    *homeRegion,
		handoffSecret: *handoffSecret,
	}, accountQueries, logger)

	// Trace storage wiring. The S3 client uses path-style requests
	// so the same code works against AWS S3 and RustFS. An empty
	// bucket leaves /v0/runs/{id}/trace at 503.
	if *s3Bucket != "" {
		awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(),
			awsconfig.WithRegion(*s3Region))
		if err != nil {
			logger.Error("aws config failed", slog.String("error", err.Error()))
			return exitFailure
		}
		client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
			if *s3Endpoint != "" {
				o.BaseEndpoint = aws.String(*s3Endpoint)
			}
			o.UsePathStyle = true
		})
		cfg.TraceStore = tracestore.NewS3Storage(client, *s3Bucket)
		logger.Info("trace store configured",
			slog.String("bucket", *s3Bucket),
			slog.String("region", *s3Region),
			slog.String("endpoint", *s3Endpoint))
	} else if resolved, source, selected := resolveDevTraceStore(*devFixtures, *devTraceStore, *s3Bucket, cfg.TraceStore); selected {
		// Dev trace store (E72.2 / #3326, closing #1874; --dev-trace-store
		// added by E45.76 / #3601): under either dev knob with no bucket, an
		// in-memory store stands in so POST /v0/runs/{id}/trace → recordCost
		// → spend / unpriced alerts are drivable end to end. A configured
		// bucket always wins (the branch above), and the 503 warning below is
		// reserved for the case where NEITHER store is selected. Gated on
		// `selected`, not on a non-nil return: the helper's passthrough arm
		// hands back an already-wired store unchanged, and this line must
		// only ever claim a store this branch actually minted.
		cfg.TraceStore = resolved
		logger.Info("trace store: in-memory (" + source + ")")
		// The convenience of either knob buys an EPHEMERAL store: a daemon
		// that writes to a REAL repository while losing every trace bundle on
		// restart is a new posture and is worth being noisy about, so the
		// consequence is a WARN beside the Info line rather than folded into
		// it (the Info string is byte-preserved — README and serve_test quote
		// the dev-fixtures form).
		logger.Warn("trace store is EPHEMERAL: every trace bundle is lost when fishhawkd restarts "+
			"— set FISHHAWKD_S3_BUCKET (`make s3-init`) for a durable store",
			slog.String("selected_by", source))
	} else {
		logger.Warn("FISHHAWKD_S3_BUCKET not set; /v0/runs/{id}/trace will respond 503")
	}
	if *devFixtures && cfg.DevFixtures == nil {
		logger.Warn("dev fixtures requested but no database configured; surface stays off")
	}

	// Webhook receiver wiring. Secret + delivery store both need
	// to be configured for /webhooks/github to accept deliveries.
	// 24h retention covers GitHub's ~3h retry window with
	// comfortable margin without growing unboundedly.
	//
	// Prefer the Postgres-backed store when a DB pool is available:
	// dedup state survives restarts and is shared across instances
	// (a hard requirement for any horizontally-scaled deploy). Fall
	// back to MemoryStore only when no DB is configured, with a
	// noisy warning so an operator running multi-instance with
	// memory dedup can spot the hazard.
	const webhookRetention = 24 * time.Hour
	var webhookEvictor *webhook.PostgresStore
	// Dev-only stub forge (E72.3 / #3327): resolved BEFORE the secret +
	// delivery-store block below so both receivers and the dedup store come
	// up on the stub's fixed dev secrets when the operator supplied none.
	// The coexistence refusal is a boot failure, not a downgrade: a real
	// GitHub App or GitLab token beside the stub would leave the operator
	// unsure which forge a delivery reached.
	stubForgeWiring, err := resolveDevStubForge(*devStubForge, *githubAppIDStr, *gitlabToken, *webhookSecret, *gitlabWebhookSecret)
	if err != nil {
		logger.Error("dev stub forge misconfigured", slog.String("error", err.Error()))
		return exitFailure
	}
	if stubForgeWiring.Enabled {
		*webhookSecret = stubForgeWiring.GitHubWebhookSecret
		*gitlabWebhookSecret = stubForgeWiring.GitLabWebhookSecret
	}
	if *webhookSecret != "" {
		cfg.GitHubWebhookSecret = []byte(*webhookSecret)
	} else {
		logger.Warn("FISHHAWKD_GITHUB_WEBHOOK_SECRET not set; /webhooks/github will respond 503")
	}
	// GitLab is optional and deliberately asymmetric with GitHub: log
	// when configured, but do NOT warn when absent — an absent-warn
	// would nag every GitHub-only deployment.
	if *gitlabWebhookSecret != "" {
		cfg.GitLabWebhookSecret = []byte(*gitlabWebhookSecret)
		logger.Info("gitlab webhook receiver configured")
	}
	// The delivery store is shared by both receivers AND the alert ingress's
	// post-verification nonce (E35.4 / #1601), so create it when EITHER
	// secret is set or alert sources are configured (previously gated on the
	// GitHub secret alone). newWebhookDeliveryStore owns the gating + store
	// selection so this call site can't drift back to a GitHub-only gate.
	if store, evictor := newWebhookDeliveryStore(pool, *webhookSecret, *gitlabWebhookSecret, alertCfg.Sources.Len() > 0, webhookRetention); store != nil {
		cfg.WebhookDeliveries = store
		webhookEvictor = evictor
		if evictor != nil {
			logger.Info("webhook receiver configured (postgres dedup)")
		} else {
			logger.Warn("webhook receiver using memory dedup — NOT safe for multi-instance deploys; set FISHHAWKD_DATABASE_URL")
		}
	}

	// Configurable GitHub / OAuth endpoints (E44.2 / #1826). Resolved once
	// here and threaded onto the four already-override-capable GitHub clients
	// below (App, REST, OAuth web flow, identity device flow). Empty fields
	// leave each client on its github.com / api.github.com default.
	githubEndpoints := resolveGitHubEndpoints(
		*githubAPIURL, *githubUploadURL,
		*oauthAuthorizeURL, *oauthTokenURL, *oauthUserURL, *oauthOrgsURL)

	// GitHub App installation-token provider. Both ID and key file
	// must be set; either alone is a misconfiguration. Wired before
	// the webhook dispatcher / orchestrator below because both
	// capture cfg.GitHub at construction time — initializing them
	// before the App is set produces a silently-degraded backend
	// that accepts webhooks but never creates Run records.
	if *githubAppIDStr != "" || *githubAppKeyFile != "" {
		if *githubAppIDStr == "" || *githubAppKeyFile == "" {
			logger.Error("github app misconfigured: both --github-app-id and --github-app-private-key-file required")
			return exitFailure
		}
		appID, err := strconv.ParseInt(*githubAppIDStr, 10, 64)
		if err != nil || appID <= 0 {
			logger.Error("github app id invalid", slog.String("got", *githubAppIDStr))
			return exitFailure
		}
		keyBytes, err := os.ReadFile(*githubAppKeyFile)
		if err != nil {
			logger.Error("github app key read failed", slog.String("error", err.Error()))
			return exitFailure
		}
		signer, err := githubapp.NewSignerFromPEM(appID, keyBytes)
		if err != nil {
			logger.Error("github app key parse failed", slog.String("error", err.Error()))
			return exitFailure
		}
		appClient := githubapp.NewClient(signer)
		// Mode 1 (per-deployment, E44.2 / #1826): a configured API base URL
		// (GHES) overrides api.github.com for installation-token minting; empty
		// keeps the default.
		appClient.BaseURL = githubEndpoints.APIBaseURL
		// Optional Mode-2 host allowlist (E44.15 / #2093): fail-closed pinning of
		// the resolved per-installation host at mint time. Empty → nil → the
		// default scheme/parse-only validation (unchanged posture, per the #2093
		// arbitration that forge_base_url's sole writer is the trusted
		// operator-side UpsertInstallation path).
		appClient.AllowedInstallationHosts = parseInstallationHostAllowlist(*githubInstallationHostAllowlist)
		if len(appClient.AllowedInstallationHosts) > 0 {
			logger.Info("Mode-2 installation host allowlist configured (fail-closed)",
				slog.Int("entries", len(appClient.AllowedInstallationHosts)))
		}
		// Mode 2 (per-installation, E44.2 / #1826): resolve the data-resident
		// API host from installations.forge_base_url. Late-bound via the SHARED
		// endpointResolver hoisted above — a nil pool leaves it nil so
		// installationBaseURLResolver returns a nil hook and ResolveBaseURL stays
		// nil (every install keeps the deployment default). A real resolution
		// fault FAILS the mint (fail-closed, see githubapp.Client.ResolveBaseURL);
		// a NULL column / unknown installation falls back to the deployment
		// default.
		appClient.ResolveBaseURL = installationBaseURLResolver(endpointResolver, "github")
		cfg.GitHubTokens = githubapp.NewCachedProvider(appClient)
		// This REST client backs every backend → GitHub read/write, including
		// the code_scanning_alert webhook ingest (#1096), which reuses it via
		// ListCodeScanningAlerts to surface CodeQL/SAST findings to the
		// implement-review gate. Wired here once; the server consumes it as
		// cfg.GitHub — no separate code-scanning client is constructed.
		cfg.GitHub = githubclient.NewWithSigner(cfg.GitHubTokens, signer)
		// Mode 1 REST + upload host overrides (E44.2 / #1826); empty → defaults.
		cfg.GitHub.BaseURL = githubEndpoints.APIBaseURL
		cfg.GitHub.UploadBaseURL = githubEndpoints.UploadBaseURL
		// Mode 2 (per-installation, E44.16 / #2094): the REST client resolves the
		// data-resident API host from installations.forge_base_url at its
		// buildRequest choke point. It reuses the SAME github allowlist +
		// endpointResolver as the App mint (an install's forge host is identical
		// whoever reads it), so REST and mint can never route to different hosts.
		// Fail-closed on a DB fault / bad scheme / disallowed host is enforced in
		// githubclient; a nil resolver (nil pool) leaves ResolveBaseURL nil →
		// deployment default. oauth_base_url is deliberately NOT threaded here —
		// the REST client speaks to the API host, not the OAuth host.
		cfg.GitHub.AllowedInstallationHosts = appClient.AllowedInstallationHosts
		cfg.GitHub.ResolveBaseURL = installationBaseURLResolver(endpointResolver, "github")
		// Optional user-scoped projects token. Presence-only log: the token
		// is a secret and must never be logged or traced (#1114). Absent, a
		// user-owned project board stays best-effort boarded:false (#1107).
		cfg.GitHub.ProjectsToken = *projectsToken
		// Bind the SAME forge-resolved merge seam the campaign GateActor uses
		// into the server so the local auto-driver endpoint (POST
		// /v0/runs/{run_id}/auto-drive, #1700) can dispatch a delegated
		// may_merge. server.ForgeMerger routes a github-family run through the
		// githubAutoMerger leaf and any other family through the registry
		// (E45.47 / #3464).
		cfg.GateMerger = newForgeMerger(cfg.GitHub)
		logger.Info("github app + REST client configured",
			slog.Int64("app_id", appID),
			slog.Bool("projects_token_configured", *projectsToken != ""))
		if *projectsToken == "" {
			logger.Info("FISHHAWKD_PROJECTS_TOKEN not set; user-owned Projects v2 board placement stays best-effort boarded:false (#1107)")
		}
	} else if stubForgeWiring.Enabled {
		// Dev-only stub forge (E72.3 / #3327). Sits in the GitHub-App block
		// position on purpose: cfg.GitHub must be set BEFORE the dispatcher /
		// orchestrator below capture it. Both families are served from ONE
		// in-process stub through an in-process round-tripper — no socket,
		// no second port — and the gitlab adapter is registered here as the
		// ONLY gitlab registration on this path (resolveDevStubForge refused
		// a configured --gitlab-token, so resolveGitLabForge below returns
		// nil and cannot double-register).
		st := stub.New()
		cfg.GitHubTokens = stub.StaticTokens{Value: stub.InstallationToken}
		cfg.GitHub = &githubclient.Client{
			BaseURL: stub.GitHubBaseURL,
			Tokens:  cfg.GitHubTokens,
			HTTP:    st.HTTPClient(),
		}
		cfg.GateMerger = newForgeMerger(cfg.GitHub)
		forge.Register(forgegitlab.New(stub.GitLabBaseURL,
			forgegitlab.NewStaticCredentialProvider(stub.InstallationToken),
			forgegitlab.WithHTTPClient(st.HTTPClient())))
		cfg.DevStubForge = st
		logger.Warn("DEV STUB FORGE ENABLED: GitHub and GitLab are served from an in-process stub and "+
			"the loopback-only /v0/dev/forge* control routes are registered — never run this in production",
			slog.String("github_base_url", stub.GitHubBaseURL),
			slog.String("gitlab_base_url", stub.GitLabBaseURL),
			slog.Bool("github_webhook_secret_defaulted", stubForgeWiring.GitHubWebhookSecretDefaulted),
			slog.Bool("gitlab_webhook_secret_defaulted", stubForgeWiring.GitLabWebhookSecretDefaulted))
	} else {
		logger.Warn("FISHHAWKD_GITHUB_APP_ID not set; webhook dispatch and GitHub-side actions will be disabled")
	}

	// Default-branch resolver (#4660): wired once cfg.GitHub is final (both
	// the App and the dev-stub branches above) and BEFORE the orchestrator is
	// built below, so the server and the orchestrator hold the SAME shared
	// resolver instance — one TTL cache per repository.
	wireDefaultBranch(&cfg)

	// Dev-mode consequence WARN (E45.76 / #3601). Emitted ONCE, here, because
	// this is the first point at which BOTH dev surfaces are resolved
	// (cfg.DevFixtures is assigned in the pool block above, cfg.DevStubForge
	// in the chain that just closed). Keyed on the mounted surfaces — the
	// SAME predicate as server.devModeActive() — so `--dev-fixtures` without
	// `--db` (cfg.DevFixtures stays nil, the daemon is NOT in dev mode) draws
	// no denial warning; the "surface stays off" line above already covers
	// that case. Additional to the per-surface WARNs, not a replacement.
	if msg, warn := devModeBootWarning(cfg.DevFixtures != nil, cfg.DevStubForge != nil); warn {
		logger.Warn(msg)
	}

	// campaignNotifier is the issue-comment notifier the campaign driver fires
	// the human page through (E25.7). Hoisted to runServe scope so the
	// campaign-driver wiring below reuses the SAME notifier the webhook
	// dispatcher builds; nil when the GitHub/Run/Audit deps are unconfigured,
	// which makes the driver's Paged branch observe-only (pause recorded, no
	// page).
	var campaignNotifier *issuecomment.Notifier

	// Webhook dispatcher requires both the GitHub REST client (for
	// fetching the workflow spec + firing workflow_dispatch) and a
	// run repository (for creating Run records). Without either,
	// the webhook receiver still accepts deliveries but they
	// don't produce runs — useful for early dev against a backend
	// that hasn't been GitHub-wired yet.
	if cfg.GitHub != nil && cfg.RunRepo != nil && cfg.AuditRepo != nil {
		// Issue-comment notifier (#234). nil when ExternalURL is
		// empty; the dispatcher then skips the pickup-ack step
		// silently. Built once + shared between the dispatcher
		// (pickup ack) and the trace handler's plan-ready hook
		// (which goes through Server.issueNotifier separately).
		notifier := issuecomment.New(issuecomment.Deps{
			GitHub:      cfg.GitHub,
			Runs:        cfg.RunRepo,
			Audit:       cfg.AuditRepo,
			ExternalURL: cfg.ExternalURL,
		})
		cfg.WebhookDispatcher = &webhook.Dispatcher{
			GitHub:    cfg.GitHub,
			Runs:      cfg.RunRepo,
			Audit:     cfg.AuditRepo,
			Artifacts: cfg.ArtifactRepo,
			Logger:    logger,
			// RunnerKind is the --auto-start-runner-kind (#4525): with
			// local, a labeled issue or /fishhawk run comment mints a local
			// run whose first stage parks awaiting a host dispatch instead
			// of firing fishhawk.yml.
			RunnerKind: *autoStartRunnerKind,
			// Route the webhook surfaces through the Channel abstraction
			// too (ADR-015 #79): the Router satisfies the dispatcher's
			// narrower webhook.IssueNotifier subset and fans out to the v0
			// GitHub-comment channel. NewRouter over a nil *Notifier still
			// degrades to a no-op via the Router's nil-channel skipping, so
			// the empty-ExternalURL posture is unchanged.
			IssueNotifier: issuecomment.NewRouter(notifier),
			// Scaffolder opens the App-PR onboarding scaffold when the App
			// is installed on a repo or repos are added (ADR-048 / E29.7).
			// Drives the Git Data API commit + PR through cfg.GitHub.
			Scaffolder: onboarding.NewScaffolder(cfg.GitHub),
			// (campaignNotifier reuses this same notifier for the campaign
			// driver's page seam — assigned just below.)
			// PlanReviewerConfigured mirrors the run-create guard's
			// default-reviewer check (#574) so the webhook-dispatcher
			// path refuses an agent-gated plan stage with no reviewer
			// wired (#577 / ADR-027). cfg.PlanReviewers is resolved
			// earlier from the anthropic/claudecode/codex adapter
			// options; Default()==nil means no backend is configured.
			PlanReviewerConfigured: cfg.PlanReviewers != nil && cfg.PlanReviewers.Default() != nil,
			// BudgetLocation feeds the blocking periodic-budget
			// admission gate (#688 / ADR-030), shared with the
			// server's cfg.BudgetLocation so both admission seams
			// bucket spend into the same calendar window.
			BudgetLocation: budgetLocation,
			// GitLabFiles reads .fishhawk/workflows.yaml for a GitLab-triggered
			// run (E45.22 / #2043). It is the registered GitLab forge's
			// forge.FileFetcher — the SAME resolution the per-repo conventions
			// loader uses — because the GitHub client cannot accept a
			// "gitlab:<project_id>" credential scope. nil when GitLab is
			// unconfigured, which leaves GitLab run creation off rather than
			// minting a run against an unvalidated spec.
			GitLabFiles: registeredFileFetcher("gitlab"),
			// GitLabProjects binds the payload-named project to a registered
			// installation BEFORE the spec read or the pipeline trigger
			// (E45.22 / #2043). nil — no database — fails closed: GitLab run
			// creation refuses rather than acting on an unvouched project.
			GitLabProjects: gitlabProjects,
			// GitLabCIRequirements reads the project's merge-time CI
			// requirement so the GitLab create path can capture a
			// RequiredChecksSnapshot (E45.55 / #3490) — the registered
			// GitLab forge's forge.CIRequirementReader, resolved the same
			// way GitLabFiles is. nil when GitLab is unconfigured: the run
			// is still minted with a nil snapshot (greenness unknown) and
			// a WARN, so its deploy gate parks at snapshot_absent rather
			// than passing ci_green vacuously.
			GitLabCIRequirements: registeredCIRequirementReader("gitlab"),
			// ApprovalHandler is wired below after the Server
			// is constructed — the Server implements the
			// interface and holds all the deps the handler
			// needs (approval repo, role resolver, stage-check
			// repo, etc.).
		}
		logger.Info("webhook dispatcher configured")
		// Reuse this notifier as the campaign driver's page seam (E25.7). It is
		// the *Notifier directly (not the Channel router) so it satisfies the
		// driver's NotifyStatusUpdateForRun seam.
		campaignNotifier = notifier
	}

	// Orchestrator wires the run repository to the GitHub client
	// to dispatch subsequent stages after a gate passes. Same
	// dependencies as the dispatcher; without them the approval
	// handler succeeds but the next stage stays in pending.
	//
	// Artifacts + Audit enable the ADR-025 D4 decomposition fanout:
	// when the approved plan declares sub_plans, the orchestrator
	// mints child runs and parks the parent's implement stage in
	// awaiting_children. Either being nil disables the fanout
	// silently — the parent's implement stage dispatches as today.
	if cfg.RunRepo != nil {
		cfg.Orchestrator = newStageOrchestrator(cfg, logger)
		logger.Info("stage orchestrator configured")
	}

	// OIDC verification on the signing-key endpoint. Off when no
	// audience is configured; the endpoint then serves only direct
	// local requests. With an audience, every signing-key request must
	// carry a GitHub-signed JWT whose claims bind to the run's
	// repo + workflow_id.
	if *oidcAudience != "" {
		if *oidcJWKSURL != "" {
			cfg.OIDCVerifier = githuboidc.NewWithJWKSURL(*oidcJWKSURL)
			logger.Info("OIDC verifier configured (custom JWKS URL)",
				slog.String("audience", *oidcAudience),
				slog.String("jwks_url", *oidcJWKSURL))
		} else {
			cfg.OIDCVerifier = githuboidc.New()
			logger.Info("OIDC verifier configured",
				slog.String("audience", *oidcAudience))
		}
		cfg.OIDCAudience = *oidcAudience
	} else {
		logger.Warn("FISHHAWKD_OIDC_AUDIENCE not set; signing keys are issued without authentication, to requests that look local; block POST /v0/runs/{run_id}/signing-key at any proxy on this machine")
	}

	// Role resolver for the approval handler. Wired only when the
	// GitHub client is configured — without it, ListTeamMembers
	// can't run, and the approval handler falls back to "any
	// authenticated subject can approve" (the v0 demo posture).
	if cfg.GitHub != nil {
		cfg.RoleResolver = role.NewResolver(githubTeamListerAdapter{cfg.GitHub})
		logger.Info("role resolver configured")
	} else {
		logger.Warn("role resolver not configured: approval handler will accept any authenticated subject")
	}

	// Jira work-item provider (#1094). The instance URL + credentials are
	// server-side env (secrets cannot live in a checked-in repo config); the
	// per-repo conventions block selects only the project. All three must be
	// set to enable the provider — a partial config is a misconfiguration,
	// warned and left disabled (the endpoint stays 501 for provider: jira).
	// The email + token are secrets: presence-only logging, never the values
	// (the base URL is an instance address, not a secret).
	var jiraClient *jiraclient.Client
	switch {
	case *jiraBaseURL != "" && *jiraEmail != "" && *jiraAPIToken != "":
		jiraClient = jiraclient.New(*jiraBaseURL, *jiraEmail, *jiraAPIToken)
		logger.Info("jira client configured",
			slog.String("base_url", *jiraBaseURL),
			slog.Bool("credentials_configured", true))
	case *jiraBaseURL != "" || *jiraEmail != "" || *jiraAPIToken != "":
		logger.Warn("jira partially configured; all of FISHHAWKD_JIRA_BASE_URL, FISHHAWKD_JIRA_EMAIL, FISHHAWKD_JIRA_API_TOKEN are required to enable the jira provider — leaving it disabled (provider: jira responds 501)")
	}

	// GitLab work-item provider (ADR-058 Phase 2, #1856). The instance base
	// URL + token are server-side env (secrets cannot live in a checked-in
	// repo config); the per-repo conventions block selects only an optional
	// project override. Both must be set to enable the provider — a partial
	// config is a misconfiguration, warned and left disabled (the endpoint
	// stays 501 for provider: gitlab). The token is a secret: presence-only
	// logging, never the value (the base URL is an instance address, not a
	// secret). A configurable base URL covers GitLab.com SaaS and
	// self-managed instances alike.
	gitlabClient, gitlabPartial := resolveGitLabClient(*gitlabBaseURL, *gitlabToken)
	switch {
	case gitlabClient != nil:
		logger.Info("gitlab client configured",
			slog.String("base_url", *gitlabBaseURL),
			slog.Bool("token_configured", true))
	case gitlabPartial:
		logger.Warn("gitlab partially configured; both of FISHHAWKD_GITLAB_BASE_URL and FISHHAWKD_GITLAB_TOKEN are required to enable the gitlab provider — leaving it disabled (provider: gitlab responds 501)")
	}

	// Deployment-level conventions override (ADR-058 Phase 2, #1856),
	// retained as the BREAK-GLASS fallback inside the per-repo conventions
	// loader (#2022): still parsed fail-fast at startup, but its result now
	// feeds the loader's fallback chain (installed after server.New below)
	// instead of being installed as THE loader.
	conventionsOverride, cerr := loadConventionsOverride(*workmgmtConventions)
	if cerr != nil {
		logger.Error("invalid work-management conventions file",
			slog.String("path", *workmgmtConventions), slog.String("error", cerr.Error()))
		return exitFailure
	}

	// The destination allow-list (E44.14 / #2090) FAILS STARTUP when
	// malformed rather than degrading to an empty (strict) allow-list: a typo
	// silently reverting to strict would masquerade as the security posture
	// working while breaking a legitimate cross-namespace deployment.
	allowedDestinations, aerr := server.ParseWorkMgmtDestinationAllowList(*workmgmtAllowedDestinations)
	if aerr != nil {
		logger.Error("invalid FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS",
			slog.String("error", aerr.Error()))
		return exitFailure
	}
	if conventionsOverride != nil {
		logger.Info("work-management conventions break-glass override loaded",
			slog.String("path", *workmgmtConventions))
	}

	// Work-management providers (#1104, #1094, #1856). Register the
	// github_projects work-item + product-feedback providers, the jira
	// work-item provider, and the gitlab work-item provider so
	// fishhawk_file_issue and fishhawk_report_product_issue resolve a provider
	// instead of 501. Each provider is gated on its own client being
	// configured — an unconfigured client leaves that provider unregistered
	// and the endpoint continues to 501 (the v0 not-yet-wired posture).
	registerWorkmgmtProviders(cfg.GitHub, jiraClient, gitlabClient)
	if len(workmgmt.Registered()) > 0 || len(workmgmt.RegisteredFeedback()) > 0 {
		logger.Info("work-management providers registered",
			slog.Any("work_item", workmgmt.Registered()),
			slog.Any("feedback", workmgmt.RegisteredFeedback()))
	} else {
		logger.Warn("work-management providers not registered: fishhawk_file_issue / fishhawk_report_product_issue respond 501 until GitHub, Jira, or GitLab is configured")
	}

	// Forge providers (ADR-058 / E45.4, E45.5). Register the github adapter
	// over the same concrete cfg.GitHub client so a forge-neutral consumer
	// can resolve "github" via forge.Get instead of holding a
	// *githubclient.Client. Gated on cfg.GitHub like the github work-item
	// provider above: an unconfigured client leaves the forge registry empty
	// rather than registering a nil-backed adapter. The gitlab adapter (#1859)
	// registers alongside it when BOTH --gitlab-base-url and --gitlab-token
	// are set (the same both-or-neither guard the work-item provider uses),
	// wired with a static-token credential provider carrying the configured
	// group/project access token. A single startup log names every registered
	// forge.
	if cfg.GitHub != nil {
		forge.Register(forgegithub.New(cfg.GitHub))
	}
	// Per-forge (GitLab) Mode-2 host allowlist (E44.16 / #2094): a separate
	// allowlist from GitHub's because a workspace's github.com and gitlab.com
	// hosts differ. Non-empty emits a fail-closed presence log, mirroring the
	// App-mint allowlist line.
	gitlabInstallationAllowlist := parseInstallationHostAllowlist(*gitlabInstallationHostAllowlist)
	if len(gitlabInstallationAllowlist) > 0 {
		logger.Info("gitlab installation host allowlist configured (fail-closed)",
			slog.Int("entries", len(gitlabInstallationAllowlist)))
	}
	// Thread the SHARED endpointResolver (provider "gitlab") + the GitLab
	// allowlist onto the forge. A nil resolver (nil pool) leaves the factory's
	// hook nil → deployment-default base; fail-closed on a DB fault / bad scheme
	// / disallowed host is enforced inside the gitlabclient factory.
	glForge := resolveGitLabForge(*gitlabBaseURL, *gitlabToken,
		forgegitlab.WithResolveBaseURL(installationBaseURLResolver(endpointResolver, "gitlab")),
		forgegitlab.WithAllowedInstallationHosts(gitlabInstallationAllowlist),
	)
	if glForge != nil {
		forge.Register(glForge)
	}
	// bindGitLabOnlyGateMerger builds the fallback binding — see its doc for the
	// unbound-only condition and the nil-github-leaf fail-closed behavior
	// (E45.47 / #3464).
	if merger, bound := bindGitLabOnlyGateMerger(cfg.GateMerger, glForge); bound {
		cfg.GateMerger = merger
		logger.Info("gitlab-only merge seam bound (server.ForgeMerger, no github leaf); GitLab may_merge enabled (E45.47 / #3464)")
	}
	if len(forge.Registered()) > 0 {
		logger.Info("forge providers registered", slog.Any("forges", forge.Registered()))
	}

	// GitHub OAuth sign-in (E4.2). All three of client_id +
	// client_secret + callback_url must be set; mismatched
	// configuration logs an error and exits rather than running
	// half-configured.
	if *oauthClientID != "" || *oauthClientSecret != "" || *oauthCallbackURL != "" {
		if *oauthClientID == "" || *oauthClientSecret == "" || *oauthCallbackURL == "" {
			logger.Error("oauth misconfigured: --oauth-client-id, --oauth-client-secret, --oauth-callback-url must all be set")
			return exitFailure
		}
		// Mode 1 OAuth endpoint overrides (E44.2 / #1826): a GHES/EMU
		// deployment threads its authorize/token/user/orgs URLs; empty fields
		// keep the github.com OAuth endpoints (NewGitHubOAuth fills defaults).
		cfg.GitHubOAuth = authpkg.NewGitHubOAuth(
			*oauthClientID, *oauthClientSecret, *oauthCallbackURL, githubEndpoints.OAuth)
		cfg.AuthRedirectAfterLogin = *oauthRedirectAfterLogin
		// Forge-neutral identity provider (E39.1 / #1706). Gated on the
		// same OAuth client config: with a client_id present we construct
		// the GitHub device-flow + REST implementation; leaving the field
		// nil on the else branch lets server.New fall back to the
		// deny-by-default NoOp. The identity provider's permission/membership
		// reads authenticate with the operator-repo installation token
		// (E39.10 / #1753): the mint-authz collaborator-permission GET only
		// answers an authenticated caller with push access, so an anonymous
		// read 401s and `fishhawk token login` 500s. resolveOperatorRepoToken
		// degrades to nil (anonymous reads) when App auth is absent.
		operatorRepoToken := resolveOperatorRepoToken(cfg.GitHub, cfg.GitHubTokens, cfg.OperatorRepo)
		if operatorRepoToken == nil {
			logger.Warn("identity-provider REST reads stay anonymous: token-mint authz gate (fishhawk token login) will fail HTTP 500 until FISHHAWKD_GITHUB_APP_ID + key are configured")
		}
		// Per-installation (Mode 2) identity routing is DEFERRED, not wired here
		// (E44.16 / #2094, binding condition 1). The identity provider is a
		// boot-time SINGLETON whose interface (VerifyUser / VerifyAccessToken /
		// PermissionLevel / ResolveMembership) carries NO installation ref, and
		// oauth_base_url's only consumer would be the device-flow / OAuth LOGIN
		// host — which is pre-identification (the installation is unknown until
		// AFTER the default-host login resolves the subject + org). No genuine
		// post-identification per-installation oauth_base_url consumer exists in
		// the current code, so wiring endpointResolver here would be dead routing.
		// It stays on Mode 1 (per-deployment) endpoints; a per-installation
		// identity leg needs an interface that carries installation context — a
		// follow-up, mirroring the deferred web-OAuth leg.
		// The client secret is threaded too: it authenticates the token-login
		// client-binding check (#4627). This block already refused to boot
		// unless id + secret + callback are all set.
		cfg.IdentityProvider = resolveIdentityProvider(*oauthClientID, *oauthClientSecret, operatorRepoToken,
			githubEndpoints.IdentityAPIURL, githubEndpoints.IdentityOAuthURL)
		// Workspace-membership login gate (E44.3 / ADR-057 Amendment
		// A2, generalized in E44.8 / #1832): invited account_members
		// rows admit DB-only; the auto-join bootstrap consults a
		// provider-keyed lister map. The GitHubOAuth client is the
		// github lister (org granularity, plus EMU enterprise
		// granularity derived from the login under a data-resident
		// GHEC OAuth host); a configured FISHHAWKD_GITLAB_BASE_URL adds
		// the gitlab lister (group granularity) — it uses the USER's
		// OAuth token, never FISHHAWKD_GITLAB_TOKEN. Without a database
		// the resolver stays nil and the callback denies every sign-in
		// (fail closed).
		// membershipListers here is for THIS block's logging only; the resolver
		// itself is constructed once, below, gated on the database alone so a
		// GitLab-only deployment reaches it too (#2109 fix-up).
		membershipListers := resolveMembershipListers(cfg.GitHubOAuth, *gitlabBaseURL)
		emuAutoJoin := authpkg.IsEMUOAuthHost(githubEndpoints.OAuth.AuthorizeURL)
		logger.Info("github oauth sign-in configured",
			slog.String("callback_url", *oauthCallbackURL),
			slog.String("redirect_after_login", *oauthRedirectAfterLogin),
			slog.Bool("github_identity_provider", cfg.IdentityProvider != nil),
			slog.Bool("rest_read_token", operatorRepoToken != nil),
			slog.Any("membership_providers", sortedKeys(membershipListers)),
			slog.Bool("emu_enterprise_auto_join", emuAutoJoin))
		if _, ok := membershipListers["gitlab"]; ok {
			// The two GitLab surfaces are configured ASYMMETRICALLY:
			// the login-gate lister needs only the base URL (it
			// authenticates as the signing-in user), while the forge /
			// work-item provider additionally needs
			// FISHHAWKD_GITLAB_TOKEN and stays 501 without it. Say both
			// out loud so the "gitlab is disabled" warning above is not
			// read as covering the login gate. The lister becomes
			// REACHABLE once the GitLab browser sign-in flow is configured
			// (FISHHAWKD_GITLAB_OAUTH_*, E44.22 / #2109) — logged
			// separately below.
			logger.Info("gitlab login-gate group auto-join enabled by FISHHAWKD_GITLAB_BASE_URL alone (uses the signing-in user's OAuth token); the gitlab forge/work-item provider separately requires FISHHAWKD_GITLAB_TOKEN and stays 501 without it; configure FISHHAWKD_GITLAB_OAUTH_CLIENT_ID/_SECRET/_CALLBACK_URL to reach this lister via /v0/auth/gitlab/*")
		}
	} else {
		logger.Warn("FISHHAWKD_OAUTH_CLIENT_ID not set; /v0/auth/github/login + /callback respond 503; identity provider defaults to NoOp (deny-by-default)")
	}

	// GitLab browser sign-in (E44.22 / #2109). Per-deployment OAuth credentials
	// (client_id + client_secret + callback_url) enable /v0/auth/gitlab/login +
	// /callback, mirroring the GitHub OAuth leg. The endpoint host is
	// FISHHAWKD_GITLAB_BASE_URL — the SAME base the login-gate group lister uses,
	// so a configured base URL both registers the gitlab lister (above) and hosts
	// this sign-in flow, making the seam-first group auto-join (#1832) reachable.
	// Deployment-default only (no per-installation hook): the whole flow runs at
	// or before user identification, so no installation is knowable — mirroring
	// the deferred GitHub web-OAuth leg. All-three-or-error, like the GitHub trio;
	// a partial config exits rather than running half-configured. AuthRepo comes
	// from the database block, and the membership resolver is built just below
	// gated on the database ALONE (not on GitHub OAuth), so a GitLab-only
	// deployment reaches both; without a database the callback fails closed and
	// denies every sign-in.
	gitlabOAuth, err := resolveGitLabOAuth(*gitlabBaseURL,
		*gitlabOAuthClientID, *gitlabOAuthClientSecret, *gitlabOAuthCallbackURL)
	if err != nil {
		logger.Error("gitlab oauth misconfigured", slog.String("error", err.Error()))
		return exitFailure
	}
	if gitlabOAuth != nil {
		cfg.GitLabOAuth = gitlabOAuth
	}

	// Workspace-membership login gate (E44.3 / ADR-057 Amendment A2, generalized
	// E44.8 / #1832). Constructed here — AFTER both the GitHub and GitLab OAuth
	// blocks have populated cfg.GitHubOAuth / cfg.GitLabOAuth — and gated on the
	// DATABASE ALONE, independent of which forge OAuth leg is configured. A
	// GitLab-only deployment (a database + FISHHAWKD_GITLAB_OAUTH_* + base URL,
	// no GitHub OAuth) must reach this resolver; wiring it inside the GitHub
	// block left cfg.AuthMembership nil there, so /v0/auth/gitlab/callback denied
	// every sign-in via the nil-resolver 503 branch even though cfg.GitLabOAuth
	// was built (#2109 fix-up). The provider-keyed lister map registers github
	// (the GitHubOAuth client) and/or gitlab (the base URL) as each is
	// configured; an empty map denies every sign-in. The EMU auto-join host is
	// derived from the GitHub OAuth authorize URL and is inert when GitHub OAuth
	// is absent.
	membershipListers := resolveMembershipListers(cfg.GitHubOAuth, *gitlabBaseURL)
	if pool != nil {
		cfg.AuthMembership = authpkg.NewMembershipResolver(
			authpkg.NewAccountMembershipStore(accountdb.New(pool)),
			membershipListers,
			authpkg.WithEMUOAuthHost(githubEndpoints.OAuth.AuthorizeURL))
		logger.Info("membership resolver configured",
			slog.Any("membership_providers", sortedKeys(membershipListers)))
	} else if cfg.GitHubOAuth != nil || cfg.GitLabOAuth != nil {
		logger.Warn("membership resolver unconfigured (no database); every OAuth sign-in will be denied")
	}

	// Guarded on cfg.GitLabOAuth — the FIELD the /v0/auth/gitlab/* routes read —
	// not the local gitlabOAuth var, so deleting the `cfg.GitLabOAuth = gitlabOAuth`
	// assignment above stops this log and fails the serve-wiring test rather than
	// silently leaving the routes at 503 (#2109 fix-up).
	if cfg.GitLabOAuth != nil {
		logger.Info("gitlab oauth sign-in configured",
			slog.String("callback_url", *gitlabOAuthCallbackURL),
			slog.String("base_url", *gitlabBaseURL),
			slog.Bool("membership_resolver", cfg.AuthMembership != nil))
	}

	// GitLab federated identity provider (E66.4 / #2392). Wired AFTER both
	// OAuth blocks and gated on its OWN config pair — base URL + device
	// client id — so a GitLab-only or a device-only deployment reaches it
	// without the GitHub OAuth trio. The github entry of these maps is
	// seeded by server.New from cfg.IdentityProvider + cfg.OAuthClientID, so
	// only the gitlab entry is added here.
	//
	// The REST accessor reuses the EXISTING deployment credential
	// FISHHAWKD_GITLAB_TOKEN (no new variable), wrapped in a closure over an
	// immutable captured string — concurrency-safe by construction, with no
	// refresh and no mutable state, deliberately unlike GitHub's
	// operatorRepoToken which performs a network round-trip per call. It
	// gates ONLY the members reads; VerifyAccessToken never sees it
	// (binding condition BC1, enforced inside the provider).
	var gitlabRESTToken func(context.Context) (string, error)
	if *gitlabToken != "" {
		tok := *gitlabToken
		gitlabRESTToken = func(context.Context) (string, error) { return tok, nil }
	}
	if glIdentity := resolveGitLabIdentityProvider(*gitlabBaseURL, *gitlabDeviceClientID, gitlabRESTToken); glIdentity != nil {
		if cfg.IdentityProviders == nil {
			cfg.IdentityProviders = map[string]identity.IdentityProvider{}
		}
		if cfg.IdentityDeviceClientIDs == nil {
			cfg.IdentityDeviceClientIDs = map[string]string{}
		}
		if cfg.IdentityBaseURLs == nil {
			cfg.IdentityBaseURLs = map[string]string{}
		}
		cfg.IdentityProviders[identity.ProviderGitLab] = glIdentity
		cfg.IdentityDeviceClientIDs[identity.ProviderGitLab] = *gitlabDeviceClientID
		cfg.IdentityBaseURLs[identity.ProviderGitLab] = *gitlabBaseURL
		logger.Info("gitlab federated identity provider configured (fishhawk token login --provider gitlab)",
			slog.String("base_url", *gitlabBaseURL),
			slog.Bool("rest_read_token", gitlabRESTToken != nil))
	}
	for _, warning := range gitlabIdentityWarnings(*gitlabBaseURL, *gitlabDeviceClientID, *gitlabToken) {
		logger.Warn(warning)
	}

	// GitHub App manifest-flow client (E4.7). No credentials needed —
	// the conversions endpoint accepts the one-shot `code` and
	// returns App credentials in one shot. Always wired so operators
	// can self-register an App from a fresh install.
	cfg.GitHubManifest = authpkg.NewGitHubManifest(authpkg.ManifestURLs{})

	// Repo-scoped in-workspace visibility (ADR-057 Amendment A2, E44.10 /
	// #2071). Wired LAST among the config seams because it needs both a pool
	// and the identity provider resolved in the OAuth block above, and BEFORE
	// server.New because cfg is copied by value into the Server.
	//
	// RepoProviders is the cross-forge deny's row-provider resolver: with it
	// wired, a row whose owner is registered under a different forge than the
	// caller's login is denied with ZERO forge calls. It resolves through the
	// same accounts.provider discriminator the conventions loader uses; nil
	// (no database) means the row's forge is unknown, and the filter falls
	// through to the mirror rather than denying everything.
	if pool != nil {
		cfg.RepoProviders = account.NewResolver(accountdb.New(pool))
		// POST /v0/runs gitlab forge seam (E45.46 / #3463): the exact
		// project_path → installation_ref resolver, plus the deployment
		// GitLab root as the single-run read's forge_base_url fallback.
		// Same pool gate as RepoProviders — without a database the create
		// path refuses a gitlab run 503 gitlab_unconfigured.
		cfg.GitLabInstallations = account.NewGitLabProjectResolver(accountdb.New(pool))
		cfg.GitLabBaseURL = *gitlabBaseURL
		cfg.RepoVisibility = resolveRepoVisibility(
			repoacl.NewPostgresStore(pool), cfg.IdentityProvider, *repoACLTTL, logger)
	}
	logger.Info("gitlab run creation via POST /v0/runs",
		slog.Bool("installation_registry", cfg.GitLabInstallations != nil),
		slog.String("gitlab_base_url_fallback", cfg.GitLabBaseURL),
		slog.String("ref", "#3463"))
	if cfg.RepoVisibility != nil {
		logger.Info("repo-scoped read filtering enabled (non-admin workspace members see only repos they hold forge read on)",
			slog.Duration("ttl", *repoACLTTL),
			slog.Bool("cross_forge_resolver", cfg.RepoProviders != nil),
			slog.String("ref", "#2071"))
	} else {
		logger.Warn("repo-scoped read filtering DISABLED (needs both a database and a configured identity provider); every workspace member sees every run, campaign and audit entry in their account",
			slog.Bool("database", pool != nil),
			slog.Bool("identity_provider", cfg.IdentityProvider != nil),
			slog.String("ref", "#2071"))
	}

	// Fail FAST at wiring time if the run repository cannot serve the reap path
	// (#2672). Called ONCE here — after every decorator has been applied to
	// cfg.RunRepo — so the check sees the final wired value. A DB-less boot
	// leaves RunRepo nil and is unaffected (the reap endpoint already answers 503
	// reap_failure_unconfigured); a non-nil repo lacking run.StageCASTransitioner
	// would make the reap path refuse every report at runtime, so we refuse to
	// boot instead. The error is returned by the helper and logged HERE, at the
	// single distinctive call site (#2107 convention), so a call site that
	// discarded it would emit no refusal log at all.
	if err := runRepoCASWiringError(cfg.RunRepo); err != nil {
		logger.Error("run repository wiring refused startup", slog.String("error", err.Error()), slog.String("ref", "#2672"))
		return exitFailure
	}

	// Repo-authored document injection (#2242's seam; charter consumer E54.2 /
	// #2234). Wired HERE, before server.New, because cfg is copied by value
	// into the Server — a later assignment would never be seen. The two
	// Server-dependent members ride as closures over the `srv` variable
	// assigned on the next line; both are only ever called while serving a
	// request, long after that assignment.
	var srv *server.Server
	if forgeID := wireDocumentInjection(&cfg, forge.Get,
		func(ctx context.Context, owner, name string) (forge.CredentialScope, error) {
			resolve := srv.GitHubRepoScopeResolver()
			if resolve == nil {
				return forge.CredentialScope{}, errors.New("github credential-scope resolution is unavailable (GitHub App auth unconfigured)")
			}
			return resolve(ctx, owner, name)
		},
		func(ctx context.Context, runRow *runpkg.Run, stage *runpkg.Stage) ([]repodoc.Declaration, string, error) {
			return srv.CharterDocumentDeclarations(ctx, runRow, stage)
		},
	); forgeID != "" {
		logger.Info("repo-document injection active (backlog-grooming charter consumer)",
			slog.String("forge", forgeID), slog.String("ref", "#2234"))
	} else {
		logger.Info("repo-document injection inert (no registered forge can read files); a backlog-grooming prompt is refused rather than served unanchored",
			slog.String("ref", "#2234"))
	}

	// Push notifications (#2292): a half-configured sink FAILS startup with an
	// error naming the env var (never its value); no FISHHAWKD_NOTIFY_* at all
	// is a silent no-op. Built before server.New because cfg is copied by value.
	pushDispatcher, err := buildPushDispatcher(os.Getenv, cfg.AuditRepo, logger)
	if err != nil {
		logger.Error("push notification configuration refused startup", slog.String("error", err.Error()), slog.String("ref", "#2292"))
		return exitFailure
	}
	cfg.PushDispatcher = pushDispatcher

	// Alert ingress (E35.4 / #1601, ADR-053 option A). The config was
	// resolved and validated at the top of runServe; this wires the dedup
	// ledger and the auto-start spec source onto cfg and logs what the
	// ingress can and cannot do.
	wireAlertTrigger(&cfg, alertCfg, pool, logger)

	// Scheduler (E79.1 / #3725). Built HERE, before server.New, because
	// cfg.Schedules (the GET /v0/schedules read seam) must be assigned before
	// cfg is copied into the Server. The run-starter rides as a closure over
	// the `srv` variable assigned on the next line; the ticker only calls it
	// from Run, which starts after that assignment (beside the campaign
	// driver below). Off by default: a flag-off boot builds nothing and
	// leaves cfg.Schedules nil, so the endpoint answers enabled:false.
	var schedTicker *scheduler.Ticker
	if start, skipReason := schedulerStartDecision(*enableScheduler, cfg, schedRepos); start {
		schedTicker = newScheduler(cfg, func(ctx context.Context, p server.ScheduledRunParams) (server.ScheduledStartOutcome, error) {
			return srv.StartScheduledRun(ctx, p)
		}, logger, *schedulerInterval, schedRepos, *schedulerRunnerKind)
		cfg.Schedules = schedulerSnapshotSource{ticker: schedTicker}
	} else if *enableScheduler {
		logger.Warn(skipReason)
	}

	// Interim dispatch hold (E85.11 / #4330): built BEFORE newServer copies
	// cfg, and the SAME pointer goes to the ops monitor ticker below, which
	// updates it every tick. nil (monitor off, --ops-monitor-dispatch-hold
	// off, or a non-local deployment) leaves cfg.HostAdmissionHold nil and
	// the host-dispatch marker unchanged. The hold is keyed to the measured
	// host (#5619): --ops-monitor-host-label, else this daemon's own host
	// label from the ladder fishhawk-mcp uses. INTERIM: ADR-100's adaptive
	// concurrency controller absorbs it.
	hostLabel := serveOpsMonitorSeams.HostLabel
	if hostLabel == nil {
		hostLabel = mcpserver.ProcessHostLabel
	}
	opsHold := opsAdmissionHold(opsMonitorConf, hostLabel, logger)
	if opsHold != nil {
		cfg.HostAdmissionHold = opsHold
	}

	// ADR-093 D8 boot instant (#4298, ruling R8a): captured on the DATABASE
	// clock right before newServer, so before every goroutine that can admit
	// a merge-queue entry (the auto-drive and scheduler loops, the pump, the
	// HTTP listener). The boot pump re-claims only admissions older than it.
	// Pinned by TestServeGo_CapturesMergeQueueBootAtBeforeServing.
	cfg.MergeQueueBootAt = captureMergeQueueBootAt(context.Background(), cfg.MergeQueue, logger)

	// Campaign-driver start decision (#4525), computed ONCE before newServer
	// copies cfg so the status read's auto_start_refusal block is reported
	// only when the driver really runs, and reused at the ticker start site.
	startCampaignDriver, campaignDriverSkipReason := campaignDriverStartDecision(*enableCampaignDriver, cfg)
	cfg.CampaignAutoStartRunnerKind = campaignAutoStartStatusKind(startCampaignDriver, *autoStartRunnerKind)
	// The advisory admission screen checks the driver's workflow (#5267).
	// Pinned by TestServeGo_CampaignDriverWorkflowIDWiring.
	cfg.CampaignDriverWorkflowID = *campaignDriverWorkflowID

	srv = newServer(cfg)

	// Per-repo work-management conventions loader (E45.16 / #2022): fetch
	// .fishhawk/work-management.yaml from the filing repo's OWN forge,
	// resolved via the ADR-057/ADR-058 accounts.provider discriminator, with
	// the break-glass override parsed above as the fallback. Wired after
	// server.New (the GitHub scope resolution lives on the Server) and after
	// forge.Register above (the fetchers come from the registry). Without a
	// database the discriminator resolver stays nil and every filing falls
	// through to override/Default — the pre-#2022 posture.
	var accountResolver server.ProviderResolver
	if pool != nil {
		accountResolver = account.NewResolver(accountdb.New(pool))
	}
	// Load and Resolve are installed from the SAME loader instance so the
	// filing paths and the refinement surface (ADR-114 / #4626) share one
	// cache.
	conventionsRepoLoader := buildRepoConventionsLoader(srv, accountResolver, conventionsOverride, allowedDestinations)
	server.SetConventionsLoader(conventionsRepoLoader.Load)
	server.SetConventionsResolver(conventionsRepoLoader.Resolve)
	logger.Info("per-repo work-management conventions loader installed",
		slog.Bool("discriminator_resolver", accountResolver != nil),
		slog.Bool("break_glass_override", conventionsOverride != nil),
		slog.Int("allowed_destinations", len(allowedDestinations)))

	// Wire the slash-command approval handler now that the Server
	// exists (#238). The dispatcher was constructed earlier without
	// this field; we plug it in here so the dispatcher's nil-check
	// stays honest when slash-command-approval deps aren't ready.
	if cfg.WebhookDispatcher != nil {
		cfg.WebhookDispatcher.ApprovalHandler = srv
		// Board-state sync (#1012): the Server implements BoardSyncer and
		// holds the conventions loader, provider registry, run + audit repos
		// the run_started board move needs. Plugged in here for the same
		// reason as ApprovalHandler — the dispatcher was built before the
		// Server existed.
		cfg.WebhookDispatcher.BoardSyncer = srv
		// Run-admission document base commit (E55.7 / #3746): webhook-minted
		// root runs record the same pinned default-branch head the
		// CreateRunForTrigger path stamps. Plugged in here because the capture
		// reads the document seam installed on the constructed Server (whose
		// Config server.New copied by value). Without this every webhook-minted
		// run records NULL, which withholds its run-admission documents with a
		// named degradation — safe, but a fidelity loss (#3902 tracks the
		// missing direct test of this wiring).
		cfg.WebhookDispatcher.DocumentBaseCommit = srv.CaptureDocumentBaseCommit
		logger.Info("slash-command approval handler wired")
	}

	// Review-gate resolution provider seam (ADR-031 Phase 2). Register the
	// github_merge logic as the first provider — a thin Func adapter over
	// srv.ResolveReviewFromPollState, so the reviewresolver package needs no
	// import of server (no cycle). Select the configured provider by id; an
	// unknown review.resolution value fails startup (fail closed) rather than
	// silently defaulting to github_merge and masking a deployment error —
	// succeeded must always mean a verified GitHub merge. The default
	// (github_merge) wraps srv.ResolveReviewFromPollState, so the merge-status
	// reconciler's resolution path is byte-for-byte unchanged.
	reviewresolver.Register(reviewresolver.Func(reviewresolver.DefaultResolution, srv.ResolveReviewFromPollState))
	reviewResolver, err := reviewresolver.Select(cfg.ReviewResolution)
	if err != nil {
		logger.Error("review-resolution provider invalid",
			slog.String("requested", cfg.ReviewResolution),
			slog.Any("registered", reviewresolver.Registered()),
			slog.String("error", err.Error()))
		return exitFailure
	}
	logger.Info("review-gate resolution provider selected",
		slog.String("provider", reviewResolver.Name()))

	ctx, stop := serveContext()
	defer stop()

	// Start the live ModelOracle refresh goroutine (#1341). Fires an initial
	// best-effort fetch then refreshes on the ticker; stops on ctx cancellation
	// like the other background workers. A failed fetch keeps the prior snapshot
	// and fails open, so this never blocks boot. With no providers registered
	// (no API keys) the loop still runs but refreshes nothing — every Snapshot
	// stays ok=false (inert, exactly as the prior NoData default).
	go modelOracle.Run(ctx, *modelsRefreshInterval)
	logger.Info("model oracle refresh started",
		slog.Any("providers", modelProviderNames(modelProviders)),
		slog.Duration("refresh_interval", *modelsRefreshInterval),
		slog.Duration("staleness_threshold", *modelsStalenessThreshold))

	// Start the webhook dedup evictor when the Postgres store is
	// in use. 1h tick is fine for 24h retention — eviction lag of
	// up to an hour past TTL is harmless (rows just sit a bit
	// longer; dedup behavior is unchanged).
	if webhookEvictor != nil {
		go runWebhookEvictor(ctx, logger, webhookEvictor, webhookRetention)
		logger.Info("webhook dedup evictor started",
			slog.Duration("retention", webhookRetention))
	}

	// Start the approval SLA timeout ticker if requested. Requires
	// run + audit repos; we skip with a warn if either is missing
	// rather than failing the boot, so a partial deploy still
	// serves /healthz and read-only endpoints.
	if *enableSLATimer {
		if cfg.RunRepo == nil || cfg.AuditRepo == nil {
			logger.Warn("--enable-sla-timer set but RunRepo or AuditRepo unconfigured; ticker not started")
		} else {
			ticker := &slaTickerConfig{
				Repo:     cfg.RunRepo,
				Audit:    cfg.AuditRepo,
				Advance:  advanceFuncFor(cfg.Orchestrator),
				Logger:   logger,
				Interval: *slaInterval,
			}
			go ticker.Start(ctx)
			logger.Info("approval SLA timeout ticker started",
				slog.Duration("interval", *slaInterval))
		}
	}

	// Same off-by-default story for the dispatch watchdog (E8.4).
	// Stages stuck in 'dispatched' past --dispatch-watchdog-timeout
	// are transitioned to failed-C and an audit entry is appended.
	if *enableDispatchWatchdog {
		if cfg.RunRepo == nil || cfg.AuditRepo == nil {
			logger.Warn("--enable-dispatch-watchdog set but RunRepo or AuditRepo unconfigured; ticker not started")
		} else {
			// The startup pre-check above already refused to boot if RunRepo
			// lacks the dispatch-liveness capability, so the ticker's own
			// Repo-type-assert resolves it — no explicit Liveness needed here.
			ticker := &dispatchwatchdog.Ticker{
				Repo:     cfg.RunRepo,
				Audit:    cfg.AuditRepo,
				Advance:  advanceFuncFor(cfg.Orchestrator),
				Logger:   logger,
				Interval: *dispatchWatchdogInterval,
				Timeout:  *dispatchWatchdogTimeout,
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("dispatch watchdog exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("dispatch watchdog started",
				slog.Duration("interval", *dispatchWatchdogInterval),
				slog.Duration("timeout", *dispatchWatchdogTimeout))
		}
	}

	// Stall watch (#5497): page-only. Same off-by-default and
	// warn-and-skip posture as the dispatch watchdog.
	if *enableStallWatch {
		if cfg.RunRepo == nil || cfg.AuditRepo == nil {
			logger.Warn("--enable-stall-watch set but RunRepo or AuditRepo unconfigured; ticker not started")
		} else {
			ticker := &stallwatch.Ticker{
				FailedStages: stallWatchScanner(srv.ScanFailedStageStalls),
				Children:     stallWatchScanner(srv.ScanUndispatchedChildStalls),
				MergeBase:    stallWatchScanner(srv.ScanMergeBaseOverdue),
				Threshold:    *stallWatchThreshold,
				Lookback:     *stallWatchLookback,
				Interval:     *stallWatchInterval,
				Logger:       logger,
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("stall watch exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("stall watch started",
				slog.Duration("interval", *stallWatchInterval),
				slog.Duration("threshold", *stallWatchThreshold),
				slog.Duration("lookback", *stallWatchLookback))
		}
	}

	// Reaction-polling worker (#360). Catches the 👍-as-approval
	// path GitHub doesn't deliver via webhooks. Off by default; on
	// requires RunRepo + AuditRepo + a GitHub client + a server
	// implementing the approval handler. Same fall-through posture
	// as the SLA / dispatch watchdog tickers.
	if *enableReactionPoller {
		switch {
		case cfg.RunRepo == nil || cfg.AuditRepo == nil:
			logger.Warn("--enable-reaction-poller set but RunRepo or AuditRepo unconfigured; ticker not started")
		case cfg.GitHub == nil:
			logger.Warn("--enable-reaction-poller set but GitHub client unconfigured (no app id?); ticker not started")
		default:
			ticker := &reactionpoller.Ticker{
				Runs:         cfg.RunRepo,
				Audit:        cfg.AuditRepo,
				Reactions:    cfg.GitHub,
				Approvals:    srv,
				Logger:       logger,
				FastInterval: *reactionPollerFastInterval,
				SlowInterval: *reactionPollerSlowInterval,
				AgeThreshold: *reactionPollerAgeThreshold,
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("reaction poller exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("reaction poller started",
				slog.Duration("fast_interval", *reactionPollerFastInterval),
				slog.Duration("slow_interval", *reactionPollerSlowInterval),
				slog.Duration("age_threshold", *reactionPollerAgeThreshold))
		}
	}

	// Merge-status reconciler (ADR-031 Phase 1). Catch-net for a
	// missed pull_request.closed webhook: resolves a review gate on a
	// verified PR merge state through the SAME path the webhook uses.
	// Off by default; on requires RunRepo + AuditRepo + a GitHub client
	// + the server (Resolver). Same fall-through posture as the other
	// tickers.
	if *enableMergeReconciler {
		switch {
		case cfg.RunRepo == nil || cfg.AuditRepo == nil:
			logger.Warn("--enable-merge-reconciler set but RunRepo or AuditRepo unconfigured; ticker not started")
		case !mergeReconcilerForgeAvailable(cfg.GitHub, glForge):
			logger.Warn("--enable-merge-reconciler set but no forge configured (no GitHub app id and no GitLab forge?); ticker not started")
		default:
			// mergeReconcilerPollSources builds both poll sources — see its doc for
			// the typed-nil PRGetter trap and the ForgeResolver rationale (E45.47 /
			// #3464).
			prGetter, forgeResolver := mergeReconcilerPollSources(cfg.GitHub)
			ticker := &mergereconciler.Ticker{
				Runs:          cfg.RunRepo,
				PRGetter:      prGetter,
				ForgeResolver: forgeResolver,
				// Resolver is the config-selected review-resolution provider
				// (ADR-031 Phase 2). For the github_merge default it wraps
				// srv.ResolveReviewFromPollState, so resolution is byte-for-byte
				// unchanged. NOTE: the Func adapter is not *server.Server, so
				// Tick's Resolver-upgrade type assertions for the optional
				// DriveObserver / BoardTransitionHealer no longer fire off
				// Resolver — wire those (and LineageReverifier, as before)
				// explicitly so the merge-reconciler behavior is preserved.
				Resolver:              reviewResolver,
				LineageReverifier:     srv,
				AuditCheckRepublisher: srv,
				DriveObserver:         srv,
				BoardTransitionHealer: srv,
				Logger:                logger,
				Interval:              *mergeReconcilerInterval,
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("merge reconciler exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("merge-status reconciler started",
				slog.Duration("interval", *mergeReconcilerInterval))
		}
	}

	// Deploy reconciler (#1386 / E23.6). Polls a delegating deploy stage's
	// external GitHub Actions run to a terminal outcome and resolves the
	// stage through srv.ResolveDeploymentFromPollState — the deploy-side
	// analogue of the merge-status reconciler. Off by default; on requires
	// RunRepo + AuditRepo + a GitHub client + the server (Resolver). Same
	// fall-through posture as the other tickers.
	if *enableDeployReconciler {
		// The deploy reconciler needs the narrow DeployStageSource capability
		// (awaiting-deployment listing), which the concrete repo carries but
		// the broad run.Repository interface does not — assert for it directly.
		deployStageSource, hasDeployListing := cfg.RunRepo.(deployreconciler.DeployStageSource)
		switch {
		case cfg.RunRepo == nil || cfg.AuditRepo == nil:
			logger.Warn("--enable-deploy-reconciler set but RunRepo or AuditRepo unconfigured; ticker not started")
		case cfg.GitHub == nil:
			logger.Warn("--enable-deploy-reconciler set but GitHub client unconfigured (no app id?); ticker not started")
		case !hasDeployListing:
			logger.Warn("--enable-deploy-reconciler set but RunRepo does not support deploy-stage listing; ticker not started")
		default:
			ticker := &deployreconciler.Ticker{
				Runs:     deployStageSource,
				GH:       cfg.GitHub,
				Audit:    cfg.AuditRepo,
				Resolver: srv,
				Logger:   logger,
				Interval: *deployReconcilerInterval,
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("deploy reconciler exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("deploy reconciler started",
				slog.Duration("interval", *deployReconcilerInterval))
		}
	}

	// Merge-outcome CI observer (E82.2 / #3779). Fixes each merged run's
	// merge-commit CI conclusion once, at maturity. Off by default; the
	// tested constructor names the missing dependency when it cannot start.
	if t, reason := mergeoutcome.NewCITicker(mergeoutcome.CITickerConfig{
		Enabled: *enableMergeOutcomeObserver, Runs: cfg.RunRepo, Audit: cfg.AuditRepo, GitHub: cfg.GitHub,
		Logger: logger, Interval: *mergeOutcomeInterval, Window: *mergeOutcomeCIWindow,
	}); t != nil {
		go func() {
			if err := t.Run(ctx); err != nil {
				logger.Error("merge-outcome CI observer exited with error", slog.String("error", err.Error()))
			}
		}()
		logger.Info("merge-outcome CI observer started",
			slog.Duration("interval", *mergeOutcomeInterval), slog.Duration("window", *mergeOutcomeCIWindow))
	} else if *enableMergeOutcomeObserver {
		logger.Warn("--enable-merge-outcome-observer set but " + reason + "; ticker not started")
	}

	// One-shot startup run-completion recovery (ADR-031 chain, #727).
	// The merge-resolution path used to transition the review stage
	// without completing the run, leaving runs stuck {all stages
	// terminal, run non-terminal} forever. ReconcileStuckRuns advances
	// only runs whose stages are already all-terminal, so it is a cheap
	// idempotent self-heal on every boot. Run unconditionally (gated only
	// on the wiring); best-effort — a recovery failure logs at warn and
	// never blocks server start.
	if cfg.Orchestrator != nil && cfg.RunRepo != nil {
		if n, err := cfg.Orchestrator.ReconcileStuckRuns(ctx); err != nil {
			logger.Warn("startup stuck-run reconciliation failed", slog.String("error", err.Error()))
		} else if n > 0 {
			logger.Info("startup stuck-run reconciliation completed", slog.Int("rescued", n))
		}
	}

	// One-shot startup orphaned-review recovery (#1781, #4077). A fishhawkd
	// restart mid-review kills the detached reviewing goroutine, so no terminal
	// *_reviewed/*_review_failed entry lands and review_status stays 'pending'
	// forever, wedging the plan/implement gate. ReconcileOrphanedReviews
	// RE-DISPATCHES each eligible orphaned round (advisory, reviewer wired,
	// under the re-dispatch depth cap, not superseded, its plan artifact or
	// diff source recoverable) against the same plan artifact or reviewed head,
	// auditing review_round_redispatched; the dispatch runs in a bgReviews
	// goroutine, so this call does not wait on reviewers and the listener is
	// not delayed. Every other round dispatched by a prior process keeps the
	// #1781 closure: the missing terminal *_review_failed entries are
	// synthesized with a reason naming why it was not re-dispatched, flipping
	// review_status to a terminal 'failed' the operator can re-trigger. The
	// returned count is the runs so terminated. Best-effort — a failure logs at
	// warn and never blocks server start. Gated on the audit + run wiring the
	// pass reads/writes.
	if srv != nil && cfg.RunRepo != nil && cfg.AuditRepo != nil {
		if n, err := srv.ReconcileOrphanedReviews(ctx); err != nil {
			logger.Warn("startup orphaned-review reconciliation failed", slog.String("error", err.Error()))
		} else if n > 0 {
			logger.Info("startup orphaned-review reconciliation completed", slog.Int("terminated", n))
		}
	}

	// One-shot startup stranded scope-amendment lapse (#4127): every pending
	// amendment whose stage or run already lapses it (the pre-#4127 rows, or
	// one a crash left between a terminal commit and its observer) is lapsed
	// with its scope_amendment_lapsed entry. Idempotent; never blocks start.
	if cfg.ScopeAmendmentRepo != nil {
		lapser, _ := cfg.ScopeAmendmentRepo.(scopeamendment.Lapser)
		scopeamendment.BackfillStranded(ctx, lapser, logger)
	}

	// Self-consistency invariant monitor (#764). Generalizes the
	// one-shot startup ReconcileStuckRuns above into a periodic sweep:
	// invariant 1 (all-stages-terminal + run non-terminal) auto-
	// reconciles via the same Orchestrator method; invariant 2 (review
	// awaiting_approval + null PR on a push-and-open-pr run) is surface-
	// only (audit + WARN). Off by default to match the other tickers'
	// dev-loop posture. Requires RunRepo + AuditRepo; Reconcile is wired
	// only when the Orchestrator is configured.
	if *enableInvariantMonitor {
		if cfg.RunRepo == nil || cfg.AuditRepo == nil {
			logger.Warn("--enable-invariant-monitor set but RunRepo or AuditRepo unconfigured; monitor not started")
		} else {
			var reconcile func(context.Context) (int, error)
			if cfg.Orchestrator != nil {
				reconcile = cfg.Orchestrator.ReconcileStuckRuns
			}
			ticker := &invariantmonitor.Ticker{
				Runs:      cfg.RunRepo,
				Audit:     cfg.AuditRepo,
				Reconcile: reconcile,
				Logger:    logger,
				Interval:  *invariantMonitorInterval,
			}
			// Lineage sweep (ADR-035, #868): re-verify open-PR running
			// runs for a foreign commit pushed between report boundaries.
			// Wired only when a GitHub client is present — the sweep is a
			// no-op without one (ReverifyBranchLineage fail-opens on a nil
			// GitHub client), so leaving Lineage nil keeps the intent
			// explicit. Mirrors the merge reconciler's GitHub-nil guard.
			if cfg.GitHub != nil {
				ticker.Lineage = srv
			}
			go func() {
				if err := ticker.Run(ctx); err != nil {
					logger.Error("invariant monitor exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("invariant monitor started",
				slog.Duration("interval", *invariantMonitorInterval),
				slog.Bool("lineage_sweep", cfg.GitHub != nil))
		}
	}

	// Ops monitor (E85.1 / #4142): host and process health probes. Started on
	// its own goroutine AFTER the server is constructed, so a slow or
	// panicking probe can never block or crash startup (startOpsMonitor
	// recovers; opsmonitor.Sweep bounds each probe). Without a database the
	// postgres, runners and amendment probes read unknown; it never logs at
	// ERROR.
	if opsMonitorConf != nil {
		deps := opsMonitorDeps{
			Audit:      cfg.AuditRepo,
			Runs:       cfg.RunRepo, // a nil run.Repository converts to a nil RunReader
			Amendments: opsAmendmentReader(pool),
			Ping:       poolPing(pool),
			GitHub:     cfg.GitHub,
			Logger:     logger,
			Seams:      serveOpsMonitorSeams,
			Hold:       opsHold,
		}
		startOpsMonitor(ctx, newOpsMonitorTicker(*opsMonitorConf, deps), logger)
		started := []any{
			slog.String("deployment", string(opsMonitorConf.Deployment)),
			slog.Duration("interval", opsMonitorConf.Interval),
			slog.Duration("quiet_window", opsMonitorConf.QuietWindow),
			slog.Bool("notify_issue", opsMonitorConf.NotifyIssue > 0 && cfg.GitHub != nil),
			slog.Bool("dispatch_hold", opsHold != nil),
		}
		if opsHold != nil {
			started = append(started, slog.String("dispatch_hold_host", opsHold.Host()))
		}
		logger.Info("ops monitor started", started...)
	}

	// Child-completion sweeper (#455 / ADR-025 D4). Resolves parent
	// stages parked in awaiting_children when every decomposed
	// child run reaches a terminal state. Off by default for the
	// same dev-loop reason as the SLA / dispatch watchdog tickers.
	if *enableChildCompletionSweeper {
		switch {
		case cfg.RunRepo == nil || cfg.AuditRepo == nil:
			logger.Warn("--enable-child-completion-sweeper set but RunRepo or AuditRepo unconfigured; sweeper not started")
		case cfg.Orchestrator == nil:
			logger.Warn("--enable-child-completion-sweeper set but Orchestrator unconfigured; sweeper not started")
		default:
			sweeper := newChildCompletionSweeper(cfg, logger, *childCompletionInterval)
			go func() {
				if err := sweeper.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
					logger.Error("child-completion sweeper exited with error", slog.String("error", err.Error()))
				}
			}()
			logger.Info("child-completion sweeper started",
				slog.Duration("interval", *childCompletionInterval))
		}
	}

	// Campaign-driver ticker (E25.5 / #1444 / ADR-047 Track C). Mechanically
	// advances each running campaign: starts runs for dependency-eligible
	// issues (bounded by a concurrency cap) and settles items when their runs
	// reach terminal, re-deriving the campaign state. Off by default to match
	// the other tickers' dev-loop posture. The fail-closed switch refuses to
	// start when a required dependency is unwired (the started runs are minted
	// through srv.StartRunForCampaignIssue, which needs the GitHub client to
	// resolve the workflow spec). MECHANICAL advancement only — started runs
	// park at their gates for the operator-agent until E25.6/E25.7 land.
	if startCampaignDriver {
		ticker := newCampaignDriver(cfg, srv, logger, campaignNotifier, *campaignDriverInterval, *campaignDriverWorkflowID, *campaignDriverWorkflowRef, *autoStartRunnerKind)
		go func() {
			if err := ticker.Run(ctx); err != nil {
				logger.Error("campaign driver exited with error", slog.String("error", err.Error()))
			}
		}()
		logger.Info("campaign driver started",
			slog.Duration("interval", *campaignDriverInterval),
			slog.String("workflow_id", *campaignDriverWorkflowID),
			slog.String("auto_start_runner_kind", *autoStartRunnerKind))
	} else if *enableCampaignDriver {
		logger.Warn(campaignDriverSkipReason)
	}

	// Scheduler ticker (E79.1 / #3725), constructed before server.New above
	// (schedTicker is non-nil only when schedulerStartDecision allowed it).
	// Every window is started through srv.StartScheduledRun, which drives the
	// existing handleCreateRun in-process, so a scheduled run passes the same
	// admission controls and stops at every gate a hand-started run does.
	if schedTicker != nil {
		go func() {
			if err := schedTicker.Run(ctx); err != nil {
				logger.Error("scheduler exited with error", slog.String("error", err.Error()))
			}
		}()
		logger.Info("scheduler started",
			slog.Duration("interval", *schedulerInterval),
			slog.String("repos", strings.Join(schedRepos, ",")),
			slog.String("runner_kind", *schedulerRunnerKind))
	}

	// ADR-092 held-pass queue liveness (#4200): pump every base with a held
	// or live entry once at boot and then every minute. A pump drops a live
	// entry whose run went terminal and re-claims a stale admission, so a base
	// stalled by a path no event hook releases recovers within one tick.
	if cfg.MergeQueue != nil {
		go srv.RunMergeCandidateQueuePump(ctx, server.MergeCandidateQueuePumpInterval)
		logger.Info("merge-candidate queue pump started",
			slog.Duration("interval", server.MergeCandidateQueuePumpInterval))
		// ADR-112 R3/R5 (#4632): the yield re-probe, a sibling ticker at the
		// pump interval: it surfaces a yield once per episode and re-probes
		// at most one due yielded entry per base per tick.
		go srv.RunMergeQueueYieldReprobe(ctx, server.MergeCandidateQueuePumpInterval)
		logger.Info("merge-queue yield re-probe started",
			slog.Duration("interval", server.MergeCandidateQueuePumpInterval),
			slog.Duration("approval_wait", approvalWait), slog.Duration("gate_wait", gateWait))
	}

	// ADR-159 D4 captain-request retirement sweep (#5935): every
	// Limits.SweepInterval, a bounded batch of open requests with a declared
	// predicate is re-evaluated, repairing any transition a hook missed and
	// retiring expires_at. Stops on ctx cancellation like the other tickers.
	if captainRequestEvaluator != nil {
		go captainRequestEvaluator.RunSweeper(ctx)
		logger.Info("captain-request retirement sweeper started",
			slog.Duration("interval", captainrequest.DefaultLimits().SweepInterval),
			slog.Int("batch", captainrequest.DefaultLimits().SweepBatch))
	}

	// E116.5 / #5714 R6: the traffic-independent watch-hold sweep releases
	// lapsed episodes, repairs a lost supersede release, retries pending hold
	// notices and escalates crossed delay multiples with no client reading a
	// held run. It enumerates every set row each tick (no window).
	srv.StartWatchHoldSweep(ctx, server.WatchHoldSweepInterval)
	logger.Info("watch-hold sweep started", slog.Duration("interval", server.WatchHoldSweepInterval))
	// The #6019 (ADR-151 D2(c)) watch act-notice sweep: delivers every
	// notice a watch promotion owes that its detached inline delivery did not
	// finish. It pages every watch act from sequence 0 each tick (no window,
	// no newest-N), registers with the server's drain before its goroutine
	// starts, and logs a WARN and starts nothing without the sequence reader,
	// the guarded append or the crew mailbox. Pinned by
	// TestServeGo_StartsWatchActNoticeSweep.
	srv.StartWatchActNoticeSweep(ctx, server.WatchActNoticeSweepInterval)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start() }()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("server start failed", slog.String("error", err.Error()))
			return exitFailure
		}
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		logger.Error("shutdown failed", slog.String("error", err.Error()))
		return exitFailure
	}
	// Drain in-flight push deliveries AFTER the HTTP server stopped accepting
	// requests (so no handler enqueues behind the close), under one overall
	// deadline that never waits on an abandoned Deliver.
	closePushDispatcher(pushDispatcher, pushDrainTimeout, logger)
	logger.Info("shutdown complete")
	return exitOK
}

// githubTeamListerAdapter bridges *githubclient.Client (whose
// ListTeamMembers returns []githubclient.TeamMember) and
// role.TeamLister (whose method returns []role.TeamMember). Pure
// type-conversion glue; the two struct shapes are byte-identical.
type githubTeamListerAdapter struct {
	c *githubclient.Client
}

func (a githubTeamListerAdapter) ListTeamMembers(ctx context.Context, scope forge.CredentialScope, org, slug string) ([]role.TeamMember, error) {
	got, err := a.c.ListTeamMembers(ctx, scope, org, slug)
	if err != nil {
		return nil, err
	}
	out := make([]role.TeamMember, 0, len(got))
	for _, m := range got {
		out = append(out, role.TeamMember{Login: m.Login, ID: m.ID})
	}
	return out, nil
}

// runWebhookEvictor periodically deletes webhook_deliveries rows
// older than retention. 1h tick is fine for 24h retention — a row
// sitting up to an hour past TTL is harmless because dedup
// behavior is unchanged (the row was already evictable; we just
// haven't reclaimed space yet). Exits when ctx is cancelled.
func runWebhookEvictor(ctx context.Context, logger *slog.Logger, store *webhook.PostgresStore, retention time.Duration) {
	const interval = time.Hour
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	evict := func() {
		evictCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		n, err := store.Evict(evictCtx, time.Now().UTC().Add(-retention))
		if err != nil {
			logger.LogAttrs(ctx, slog.LevelWarn, "webhook evict failed",
				slog.String("error", err.Error()))
			return
		}
		if n > 0 {
			logger.LogAttrs(ctx, slog.LevelInfo, "webhook evict",
				slog.Int64("rows", n),
				slog.Duration("retention", retention))
		}
	}

	// Fire once at startup so a long-lived deployment that just
	// restarted catches up on accumulated rows without waiting the
	// full interval.
	evict()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			evict()
		}
	}
}

// slaTickerConfig wraps the inputs sla.Ticker needs so serve.go
// doesn't import internal/sla directly until ticker startup time.
// Keeps the import surface narrow and avoids a serve-startup cost
// when the feature flag is off.
type slaTickerConfig struct {
	Repo     runpkg.Repository
	Audit    audit.Repository
	Advance  func(ctx context.Context, runID uuid.UUID) error
	Logger   *slog.Logger
	Interval time.Duration
}

func (c *slaTickerConfig) Start(ctx context.Context) {
	t := &slapkg.Ticker{
		Repo:     c.Repo,
		Audit:    c.Audit,
		Advance:  c.Advance,
		Logger:   c.Logger,
		Interval: c.Interval,
	}
	if err := t.Run(ctx); err != nil {
		c.Logger.Error("sla ticker exited with error", slog.String("error", err.Error()))
	}
}

// childCompletionAdvancer adapts *orchestrator.Orchestrator to the
// childcompletion.Advancer interface (Advance returning just an
// error). Keeps childcompletion's import graph clean of orchestrator
// internals like Outcome.
type childCompletionAdvancer struct {
	o *orchestrator.Orchestrator
}

func (a childCompletionAdvancer) Advance(ctx context.Context, runID uuid.UUID) error {
	if a.o == nil {
		return nil
	}
	_, err := a.o.Advance(ctx, runID)
	return err
}

// IntegrateSlices satisfies childcompletion.Integrator by delegating to
// the orchestrator's fan-in step (ADR-041 / #1142) and converting the
// orchestrator's *SliceConflict (and, via translateSliceHeadMissing, its
// *SliceHeadMissingError, #4079) to childcompletion's identical types — the
// bridge that keeps childcompletion's import graph free of orchestrator.
func (a childCompletionAdvancer) IntegrateSlices(ctx context.Context, parentRunID uuid.UUID) (*childcompletion.SliceConflict, error) {
	if a.o == nil {
		return nil, nil
	}
	conflict, err := a.o.IntegrateSlices(ctx, parentRunID)
	if err != nil || conflict == nil {
		return nil, translateSliceHeadMissing(err)
	}
	return toChildcompletionConflict(conflict), nil
}

// toChildcompletionConflict converts the orchestrator's *SliceConflict into
// childcompletion's identical type, field for field — including the ADR-096 D4
// / #4294 base attribution. It is the ONE copy both adapter integration methods
// (IntegrateSlices, IntegrateCompletedWave) route through, so the
// slice_integration_conflict payload the sweeper writes cannot drift from the
// orchestrator's by a field one method forgot. nil maps to nil.
func toChildcompletionConflict(c *orchestrator.SliceConflict) *childcompletion.SliceConflict {
	if c == nil {
		return nil
	}
	return &childcompletion.SliceConflict{
		SliceIndex:           c.SliceIndex,
		ChildRunID:           c.ChildRunID,
		Detail:               c.Detail,
		BaseSHA:              c.BaseSHA,
		ConflictingBasePaths: c.ConflictingBasePaths,
		BaseAttribution:      c.BaseAttribution,
		CompareTruncated:     c.CompareTruncated,
	}
}

// translateSliceHeadMissing converts an orchestrator *SliceHeadMissingError
// (#4079), wrapped or not, into childcompletion's identical type, carrying the
// original error text as Detail, so the sweeper can park the parent on it
// without importing orchestrator. Every other error — nil included — passes
// through unchanged. Both adapter integration methods route their error
// through it.
func translateSliceHeadMissing(err error) error {
	var missing *orchestrator.SliceHeadMissingError
	if !errors.As(err, &missing) {
		return err
	}
	return &childcompletion.SliceHeadMissingError{
		SliceIndex: missing.SliceIndex,
		ChildRunID: missing.ChildRunID,
		Branch:     missing.Branch,
		Detail:     err.Error(),
	}
}

// IntegrateCompletedWave satisfies childcompletion.WaveIntegrator by
// delegating to the orchestrator's between-wave fan-in (#2363) and converting
// the orchestrator's *SliceConflict to childcompletion's identical type —
// the same bridge IntegrateSlices uses to keep childcompletion's import graph
// free of orchestrator. Returns (false, nil, nil) when the orchestrator is
// unconfigured, matching the other adapter methods' nil-safe posture.
func (a childCompletionAdvancer) IntegrateCompletedWave(ctx context.Context, parentRunID uuid.UUID) (bool, *childcompletion.SliceConflict, error) {
	if a.o == nil {
		return false, nil, nil
	}
	integrated, conflict, err := a.o.IntegrateCompletedWave(ctx, parentRunID)
	if err != nil || conflict == nil {
		return integrated, nil, translateSliceHeadMissing(err)
	}
	return integrated, toChildcompletionConflict(conflict), nil
}

// DispatchChildren satisfies childcompletion.ChildDispatcher by
// delegating to the orchestrator's concurrent decomposed-child dispatch
// (E24.3 / #1143) — the sweeper's fail-closed backstop. Returns (0, nil)
// when the orchestrator is unconfigured, matching the other adapter
// methods' nil-safe posture.
func (a childCompletionAdvancer) DispatchChildren(ctx context.Context, parentRunID uuid.UUID) (int, error) {
	if a.o == nil {
		return 0, nil
	}
	return a.o.DispatchDecomposedChildren(ctx, parentRunID)
}

// LockFanInSettle satisfies childcompletion.FanInSettleLocker by delegating to
// the orchestrator's per-parent fan-in settle lock (#4610), so the sweeper
// serializes its settle with the event-driven settle and the /consolidate
// handler. A nil orchestrator returns a callable no-op unlock, matching the
// other adapter methods' nil-safe posture.
func (a childCompletionAdvancer) LockFanInSettle(parentRunID uuid.UUID) func() {
	if a.o == nil {
		return func() {}
	}
	return a.o.LockFanInSettle(parentRunID)
}

// newStageOrchestrator builds the stage orchestrator from cfg. Extracted
// from runServe so the wiring is unit-testable: in particular the Drive
// engine that emits the RuleChildrenDispatch run_auto_advanced trail for
// concurrent decomposed-child dispatch (E24.3 / #1143) must be set, so a
// miswiring fails a serve-level test rather than passing behind the
// orchestrator-fake behavioral tests. Drive is nil-safe (Engine.Record/
// Recorded guard a nil receiver); it mirrors server.go's drive wiring.
// defaultBranchSource is the production default-branch Source (#4660): the
// GitHub client's shared resolver, or an UNTYPED nil for a nil client — never
// a typed-nil pointer inside the interface, which would read as configured.
func defaultBranchSource(gh *githubclient.Client) defaultbranch.Source {
	if gh == nil {
		return nil
	}
	return gh.DefaultBranches()
}

// wireDefaultBranch sets cfg.DefaultBranch from cfg.GitHub. runServe calls it
// after the GitHub client is final and before newStageOrchestrator, which
// threads the SAME instance into the orchestrator.
func wireDefaultBranch(cfg *server.Config) {
	cfg.DefaultBranch = defaultBranchSource(cfg.GitHub)
}

func newStageOrchestrator(cfg server.Config, logger *slog.Logger) *orchestrator.Orchestrator {
	return &orchestrator.Orchestrator{
		Runs:   cfg.RunRepo,
		GitHub: cfg.GitHub, // nil-safe; orchestrator skips dispatch when GitHub is nil
		// DefaultBranch is the server's shared resolver (#4660), so the
		// consolidated PR, fan-in base and consolidated-review trigger share
		// its cache with the server-side reads.
		DefaultBranch:       cfg.DefaultBranch,
		Logger:              logger,
		Artifacts:           cfg.ArtifactRepo,
		Audit:               cfg.AuditRepo,
		MaxParallelChildren: cfg.MaxParallelChildren,
		Drive:               &drive.Engine{Audit: cfg.AuditRepo, Logger: logger},
		// ExternalURL threads the operator-facing base URL into the
		// consolidated PR body's audit-log footer (#1774). Empty degrades the
		// footer URL to a relative /v0/runs/<id>/audit.
		ExternalURL: cfg.ExternalURL,
	}
}

// newChildCompletionSweeper builds the child-completion sweeper from cfg.
// Extracted from runServe so the wiring is unit-testable: the Dispatch
// backstop (childCompletionAdvancer, E24.3 / #1143) and the WaveIntegrate
// between-wave fan-in (#2363) must both be wired non-nil, so neither the
// fail-closed concurrent-dispatch top-up nor the wave-boundary integration can
// be silently omitted — a miswiring is invisible to the behavioral tests, which
// inject those fields directly. SettleLock (#4610) is wired for the same
// reason: a nil one leaves the sweeper settling outside the per-parent fan-in
// settle lock the event-driven settle and /consolidate share.
func newChildCompletionSweeper(cfg server.Config, logger *slog.Logger, interval time.Duration) *childcompletion.Sweeper {
	adapter := childCompletionAdvancer{cfg.Orchestrator}
	return &childcompletion.Sweeper{
		Runs:          cfg.RunRepo,
		Audit:         cfg.AuditRepo,
		Advance:       adapter,
		Integrate:     adapter,
		WaveIntegrate: adapter,
		Dispatch:      adapter,
		SettleLock:    adapter,
		Logger:        logger,
		Interval:      interval,
	}
}

// campaignRunStarter adapts *server.Server to campaigndriver.RunStarter: it
// starts a run for an eligible campaign issue through
// Server.StartRunForCampaignIssue (which resolves the workflow spec and routes
// through CreateRunForTrigger). Tiny by design — the driver defines the
// interface so it never imports server, and the run-creation work lives in the
// server package next to handleCreateRun.
type campaignRunStarter struct {
	srv         *server.Server
	workflowID  string
	workflowRef string
	// runnerKind is the --auto-start-runner-kind (#4525); empty means
	// github_actions. server.ResolveCampaignAutoStart applies it only to a
	// campaign that recorded no runner_kind.
	runnerKind string
}

// StartCampaignRun starts item's run with the kind and checkout
// server.ResolveCampaignAutoStart resolves for c (#4525): the campaign's
// recorded runner_kind, else --auto-start-runner-kind. A github_actions start
// stays unbound (E48.69 / #2498: the GHA auto-driver spawns no local runner,
// and a bound value would be the daemon host's own directory); a local start
// inherits the campaign's absolute working_dir binding. A refused resolution
// (a local campaign with no or a relative working_dir, or an invalid recorded
// kind) returns a *campaigndriver.StartRefusal BEFORE any forge call, so the
// driver starts no item of that campaign.
//
// A start whose run row committed but whose stages could not be created
// (*server.RunStartIncompleteError) is mapped onto
// *campaigndriver.StartIncompleteError{RunID, Err} (#5266), so the driver,
// which never imports server, can cancel the incomplete run.
func (a campaignRunStarter) StartCampaignRun(ctx context.Context, item *campaign.Item, c *campaign.Campaign) (*runpkg.Run, error) {
	if refusal := a.startRefusal(c); refusal != nil {
		return nil, refusal
	}
	r, err := a.srv.StartRunForCampaignIssue(ctx, a.startParams(item, c))
	if err != nil {
		var incomplete *server.RunStartIncompleteError
		if errors.As(err, &incomplete) {
			return nil, &campaigndriver.StartIncompleteError{RunID: incomplete.RunID, Err: err}
		}
		return nil, err
	}
	return r, nil
}

// CancelCampaignRun implements campaigndriver.RunCanceller (#5266): the
// driver cancels a minted run that ended unlinked through
// server.Server.CancelCampaignRun, a state transition to cancelled, never a
// delete.
func (a campaignRunStarter) CancelCampaignRun(ctx context.Context, runID uuid.UUID) error {
	return a.srv.CancelCampaignRun(ctx, runID)
}

var _ campaigndriver.RunCanceller = campaignRunStarter{}

// startRefusal maps a refused server.ResolveCampaignAutoStart onto the
// driver's campaign-level *campaigndriver.StartRefusal, or returns nil when the
// campaign may be auto-started. Every field is a server constant or enum value.
func (a campaignRunStarter) startRefusal(c *campaign.Campaign) *campaigndriver.StartRefusal {
	res := server.ResolveCampaignAutoStart(c, a.runnerKind)
	if !res.Refused() {
		return nil
	}
	return &campaigndriver.StartRefusal{
		Reason:           res.RefusalReason,
		RunnerKind:       res.RunnerKind,
		RunnerKindSource: res.Source,
		Detail:           res.Detail,
	}
}

// startParams builds the run-start parameters for item; callers check
// startRefusal first. An EXPEDITED item (the campaign hotfix verb, #4234) runs
// under the workflow its hotfix recorded; every other item runs under
// --campaign-driver-workflow-id. A github_actions resolution maps to an EMPTY
// RunnerKind (the repo-layer default), so the default deployment's params match
// the pre-#4525 starter apart from the AutoDispatch stamp below; any other
// resolved kind is passed through (a recorded gitlab_ci included, as
// handleStartCampaignItemRun accepts it) with the WorkingDir the resolver
// bound (non-empty only for local).
//
// Every driver-started run is stamped AutoDispatch (ADR-104 Q3, E88.2 /
// #4526): the campaign driver is the starter that marks a run for
// `fishhawk-mcp host-dispatch`, whatever its runner kind (the dispatcher
// itself only spawns local runs). The operator item-start path
// (handleStartCampaignItemRun) never reaches this starter and is marked only
// by its own explicit auto_dispatch:true (#5266); the webhook path stays
// unmarked.
func (a campaignRunStarter) startParams(item *campaign.Item, c *campaign.Campaign) server.StartRunForCampaignIssueParams {
	workflowID := a.workflowID
	if item.Expedite != nil && item.Expedite.Workflow != "" {
		workflowID = item.Expedite.Workflow
	}
	params := server.StartRunForCampaignIssueParams{
		Repo: c.Repo, IssueRef: item.IssueRef, WorkflowID: workflowID, WorkflowRef: a.workflowRef,
		AutoDispatch: true,
	}
	res := server.ResolveCampaignAutoStart(c, a.runnerKind)
	if !res.Refused() && res.RunnerKind != runpkg.RunnerKindGitHubActions {
		params.RunnerKind = res.RunnerKind
		params.WorkingDir = res.WorkingDir
	}
	return params
}

// campaignAutoStartStatusKind is the server.Config.CampaignAutoStartRunnerKind
// value (#4525): the --auto-start-runner-kind when the campaign driver starts
// (campaignDriverStartDecision), empty otherwise, so GET
// /v0/campaigns/{id}/status reports auto_start_refusal only on a deployment
// whose driver actually evaluates campaigns.
func campaignAutoStartStatusKind(driverStarts bool, kind string) string {
	if !driverStarts {
		return ""
	}
	return kind
}

// campaignDriverStartDecision reports whether the campaign-driver ticker
// should start, and a human reason when it should not. Extracted from
// runServe so the fail-closed gating is unit-testable (serve_test.go): the
// flag-off case must NOT construct/start the ticker, and a missing required
// dependency must be a logged skip rather than a nil-deref at tick time. The
// driver needs the campaign/run/audit repos (it advances campaigns) plus the
// GitHub client (the run-starter resolves the workflow spec the campaign does
// not carry).
func campaignDriverStartDecision(enabled bool, cfg server.Config) (start bool, skipReason string) {
	if !enabled {
		return false, ""
	}
	switch {
	case cfg.CampaignRepo == nil || cfg.RunRepo == nil || cfg.AuditRepo == nil:
		return false, "--enable-campaign-driver set but CampaignRepo, RunRepo, or AuditRepo unconfigured; ticker not started"
	case cfg.GitHub == nil:
		return false, "--enable-campaign-driver set but GitHub client unconfigured (campaigns carry no inline spec to start runs from); ticker not started"
	default:
		return true, ""
	}
}

// newCampaignDriver builds the campaign-driver ticker from cfg + the server
// (the run-starter adapter binds to it). Extracted from runServe so the wiring
// is unit-testable. Callers must gate on campaignDriverStartDecision first.
func newCampaignDriver(cfg server.Config, srv *server.Server, logger *slog.Logger, notifier *issuecomment.Notifier, interval time.Duration, workflowID, workflowRef, runnerKind string) *campaigndriver.Ticker {
	t := &campaigndriver.Ticker{
		Campaigns: cfg.CampaignRepo,
		Runs:      cfg.RunRepo,
		Starter:   campaignRunStarter{srv: srv, workflowID: workflowID, workflowRef: workflowRef, runnerKind: runnerKind},
		Audit:     cfg.AuditRepo,
		GateActor: newCampaignGateActor(cfg, srv, logger),
		Logger:    logger,
		Interval:  interval,
	}
	// Only set the Notifier seam when a concrete notifier was built. Assigning a
	// typed nil *issuecomment.Notifier would make the interface field non-nil
	// (the typed-nil trap), so the Paged branch would call a nil pointer instead
	// of taking the observe-only path. A genuine nil notifier → nil seam.
	if notifier != nil {
		t.Notifier = notifier
	}
	return t
}

// schedulerStartDecision reports whether the scheduler ticker (E79.1 / #3725)
// should start, and a human reason when it should not — the
// campaignDriverStartDecision shape, extracted so the fail-closed gating is
// unit-testable. The flag-off case is a SILENT skip (no reason) and builds
// nothing. Enabled, the scheduler needs the run and audit repos (the started
// runs and its outcome entries), the GitHub client (it reads each repo's spec
// through the App, like the campaign driver) and at least one repository to
// scan; a missing one is a logged skip rather than a ticker that no-ops every
// tick.
func schedulerStartDecision(enabled bool, cfg server.Config, repos []string) (start bool, skipReason string) {
	if !enabled {
		return false, ""
	}
	switch {
	case cfg.RunRepo == nil || cfg.AuditRepo == nil:
		return false, "--enable-scheduler set but RunRepo or AuditRepo unconfigured (needs a database); scheduler not started"
	case cfg.GitHub == nil:
		return false, "--enable-scheduler set but GitHub client unconfigured (the scheduler reads each repository's workflow spec through the GitHub App); scheduler not started"
	case len(repos) == 0:
		return false, "--enable-scheduler set but --scheduler-repos / FISHHAWKD_SCHEDULER_REPOS names no repository; scheduler not started"
	default:
		return true, ""
	}
}

// validateSchedulerRunnerKind refuses a --scheduler-runner-kind that
// POST /v0/runs would refuse, naming the accepted set (rendered from
// run.ValidRunnerKinds, sorted, so the message can never name a different set
// than the one enforced).
func validateSchedulerRunnerKind(kind string) error {
	if _, ok := runpkg.ValidRunnerKinds[kind]; ok {
		return nil
	}
	names := make([]string, 0, len(runpkg.ValidRunnerKinds))
	for k := range runpkg.ValidRunnerKinds {
		names = append(names, k)
	}
	sort.Strings(names)
	return fmt.Errorf("%q is not a runner kind; want one of %s", kind, strings.Join(names, ", "))
}

// autoStartRunnerKinds is the --auto-start-runner-kind accepted set (#4525):
// stricter than run.ValidRunnerKinds, because the GitHub webhook intake cannot
// fire a GitLab pipeline (the GitLab intake mints its own kind).
var autoStartRunnerKinds = []string{runpkg.RunnerKindGitHubActions, runpkg.RunnerKindLocal}

// validateAutoStartRunnerKind refuses an --auto-start-runner-kind outside
// autoStartRunnerKinds, naming the accepted set.
func validateAutoStartRunnerKind(kind string) error {
	for _, ok := range autoStartRunnerKinds {
		if kind == ok {
			return nil
		}
	}
	return fmt.Errorf("%q is not an auto-start runner kind; want one of %s", kind, strings.Join(autoStartRunnerKinds, ", "))
}

// parseSchedulerRepos splits a comma-separated owner/name repository list on
// commas, trims each entry, drops empties and duplicates (first occurrence
// wins, so the scan order is the operator's), and refuses any entry that is
// not exactly owner/name. It is shared by both repo-list flags:
// --scheduler-repos and --acceptance-spec-provisioner-repos (ADR-160 D3 /
// #5989).
func parseSchedulerRepos(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		repo := strings.TrimSpace(part)
		if repo == "" {
			continue
		}
		owner, name, ok := strings.Cut(repo, "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("%q is not an owner/name repository", repo)
		}
		if seen[repo] {
			continue
		}
		seen[repo] = true
		out = append(out, repo)
	}
	return out, nil
}

// scheduledRunStartFunc is the server.Server.StartScheduledRun shape. runServe
// binds it as a closure over the not-yet-assigned srv variable, so the ticker
// can be built before server.New (cfg.Schedules must be set before cfg is
// copied); tests bind a recording fake.
type scheduledRunStartFunc func(ctx context.Context, p server.ScheduledRunParams) (server.ScheduledStartOutcome, error)

// newScheduler builds the scheduler ticker from cfg. Callers must gate on
// schedulerStartDecision first: it relies on cfg.GitHub and cfg.AuditRepo
// being non-nil.
func newScheduler(cfg server.Config, start scheduledRunStartFunc, logger *slog.Logger, interval time.Duration, repos []string, runnerKind string) *scheduler.Ticker {
	return &scheduler.Ticker{
		Repos:      repos,
		Specs:      githubScheduleSpecSource{gh: cfg.GitHub},
		Starter:    scheduledRunStarter{start: start},
		Audit:      cfg.AuditRepo,
		RunnerKind: runnerKind,
		Interval:   interval,
		Logger:     logger,
	}
}

// scheduleSpecFetcher is the slice of *githubclient.Client the scheduler's
// spec source uses, narrowed so serve_test.go can substitute a fake.
type scheduleSpecFetcher interface {
	GetRepoInstallation(ctx context.Context, repo forge.RepoRef) (int64, error)
	GetWorkflowSpec(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, ref string) (*githubclient.FileContent, error)
}

// githubScheduleSpecSource adapts the GitHub App to scheduler.SpecSource: it
// resolves the repository's installation and fetches .fishhawk/workflows.yaml
// at the DEFAULT branch (ref ""), the same two calls
// Server.StartRunForCampaignIssue makes. The returned sha is the blob SHA,
// which becomes each scheduled run's workflow_sha.
type githubScheduleSpecSource struct {
	gh scheduleSpecFetcher
}

func (g githubScheduleSpecSource) FetchSpec(ctx context.Context, repo string) ([]byte, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, "", fmt.Errorf("scheduler repo %q is not in owner/name form", repo)
	}
	repoRef := forge.RepoRef{Owner: owner, Name: name}
	instID, err := g.gh.GetRepoInstallation(ctx, repoRef)
	if err != nil {
		return nil, "", fmt.Errorf("resolve installation for %s: %w", repo, err)
	}
	fc, err := g.gh.GetWorkflowSpec(ctx, forge.FromGitHubInstallationID(instID), repoRef, "")
	if err != nil {
		return nil, "", fmt.Errorf("fetch workflow spec for %s: %w", repo, err)
	}
	if fc == nil {
		return nil, "", fmt.Errorf("fetch workflow spec for %s: no content returned", repo)
	}
	return fc.Content, fc.SHA, nil
}

// maxAlertReplayWindow bounds --alert-replay-window. A wider window lengthens
// the span in which a captured request is replayable before the 24h nonce is
// the only defence left, and no sane sender clock needs more skew than this.
const maxAlertReplayWindow = 15 * time.Minute

// defaultMergeCandidateTransferMode is fishhawkd's verdict-transfer default:
// shadow (ADR-098 D3). server.Config's zero value is off, so only the daemon
// defaults to shadow; enforce is the captain's act.
const defaultMergeCandidateTransferMode = string(server.MergeCandidateTransferShadow)

// resolveMergeCandidateTransferConfig validates --merge-candidate-transfer /
// FISHHAWKD_MERGE_CANDIDATE_TRANSFER and wires the real classifier (go list
// over the materialized B' and H' workspaces). Any value outside
// off|shadow|enforce is an error naming the value and the allowed set.
func resolveMergeCandidateTransferConfig(mode string) (server.MergeCandidateTransferConfig, error) {
	m, err := server.ParseMergeCandidateTransferMode(mode)
	if err != nil {
		return server.MergeCandidateTransferConfig{}, fmt.Errorf("--merge-candidate-transfer / FISHHAWKD_MERGE_CANDIDATE_TRANSFER: %w", err)
	}
	return server.MergeCandidateTransferConfig{
		Mode:       m,
		Classifier: &basedelta.Classifier{Loader: &basedelta.GoListLoader{}},
	}, nil
}

// mergeQueueBootAtTimeout bounds the boot-instant read.
const mergeQueueBootAtTimeout = 10 * time.Second

// captureMergeQueueBootAt reads the ADR-093 D8 boot instant
// (mergequeue.Resumer.DatabaseNow, the DATABASE clock) for
// server.Config.MergeQueueBootAt. A nil queue answers zero silently; a queue
// that is not a Resumer, or a failed read, answers zero with a WARN. Zero
// turns the boot re-claim off and leaves the 10-minute stale re-claim
// (mergequeue.AdmissionStaleAfter) as the only recovery of a dead admission.
func captureMergeQueueBootAt(ctx context.Context, q mergequeue.Store, logger *slog.Logger) time.Time {
	if q == nil {
		return time.Time{}
	}
	rs, ok := q.(mergequeue.Resumer)
	if !ok {
		logger.Warn("merge queue: the store cannot read the database clock; the boot re-claim is off and only the stale re-claim recovers a dead admission")
		return time.Time{}
	}
	rctx, cancel := context.WithTimeout(ctx, mergeQueueBootAtTimeout)
	defer cancel()
	at, err := rs.DatabaseNow(rctx)
	if err != nil {
		logger.Warn("merge queue: the boot instant could not be read; the boot re-claim is off and only the stale re-claim recovers a dead admission",
			slog.String("error", err.Error()))
		return time.Time{}
	}
	return at
}

// resolveMergeQueueApprovalWait validates --merge-queue-approval-wait /
// FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT: a Go duration that must be positive
// (server.Config's zero value means the default, so a non-positive window has
// no meaning to pass through and refuses instead).
func resolveMergeQueueApprovalWait(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("--merge-queue-approval-wait / FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT: %q is not a Go duration: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--merge-queue-approval-wait / FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT: %q must be a positive duration", raw)
	}
	return d, nil
}

// resolveMergeWindowBound validates an ADR-156 merge-window bound flag
// (--merge-window-wait-bound / FISHHAWKD_MERGE_WINDOW_WAIT_BOUND,
// --merge-window-open-bound / FISHHAWKD_MERGE_WINDOW_OPEN_BOUND; #5753 X4):
// it must be a positive Go duration, and anything else refuses startup naming
// the flag and the env var.
func resolveMergeWindowBound(flagName, envName, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s / %s: %q is not a Go duration: %w", flagName, envName, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s / %s: %q must be a positive duration", flagName, envName, raw)
	}
	return d, nil
}

// resolveMergeQueueGateWait validates --merge-queue-gate-wait /
// FISHHAWKD_MERGE_QUEUE_GATE_WAIT (docs/adr/112 A3.2): empty answers
// approvalWait (the merge-gate window defaults to the approval wait); any
// other value must be a positive Go duration, and a non-positive or
// unparseable one refuses startup naming the flag and the env var.
func resolveMergeQueueGateWait(raw string, approvalWait time.Duration) (time.Duration, error) {
	if raw == "" {
		return approvalWait, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("--merge-queue-gate-wait / FISHHAWKD_MERGE_QUEUE_GATE_WAIT: %q is not a Go duration: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--merge-queue-gate-wait / FISHHAWKD_MERGE_QUEUE_GATE_WAIT: %q must be a positive duration", raw)
	}
	return d, nil
}

// alertTriggerConfig is the resolved alert-ingress configuration
// (E35.4 / #1601). The zero value — no sources — is the ingress OFF.
type alertTriggerConfig struct {
	Sources alerttrigger.Sources
	Window  time.Duration
}

// resolveAlertTriggerConfig validates --alert-replay-window and loads
// --alert-sources-file, resolving each source's secret_env through getenv.
// The window is validated whether or not a sources file is set, so a typo is
// caught before an operator later enables the ingress. An empty path returns
// the zero Sources (ingress off). Every failure is a startup failure: a
// malformed file, an unknown key, an unset or short secret, an unparseable
// window, or one outside (0, maxAlertReplayWindow].
func resolveAlertTriggerConfig(path, window string, getenv func(string) string) (alertTriggerConfig, error) {
	w, err := time.ParseDuration(window)
	if err != nil {
		return alertTriggerConfig{}, fmt.Errorf("--alert-replay-window / FISHHAWKD_ALERT_REPLAY_WINDOW %q is not a duration: %w", window, err)
	}
	if w <= 0 || w > maxAlertReplayWindow {
		return alertTriggerConfig{}, fmt.Errorf("--alert-replay-window / FISHHAWKD_ALERT_REPLAY_WINDOW %s is out of range; want (0, %s]", w, maxAlertReplayWindow)
	}
	out := alertTriggerConfig{Window: w}
	if path == "" {
		return out, nil
	}
	srcs, err := alerttrigger.LoadSources(path, getenv)
	if err != nil {
		return alertTriggerConfig{}, fmt.Errorf("--alert-sources-file / FISHHAWKD_ALERT_SOURCES_FILE: %w", err)
	}
	out.Sources = srcs
	return out, nil
}

// wireAlertTrigger assigns the resolved alert-ingress configuration onto cfg
// and logs it. With no sources it does nothing and logs nothing (the ingress
// is off and the route answers 503 alert_trigger_unconfigured). Otherwise:
//
//   - cfg.AlertIncidents is the Postgres dedup ledger when a pool exists;
//   - cfg.AlertSpecSource is the scheduler's GitHub App spec adapter when the
//     GitHub client is wired — assigned only then, so a nil client never
//     becomes a non-nil interface wrapping a nil pointer;
//   - one INFO line names the configured source ids;
//   - one WARN line names EVERY source with auto_start true (an incident then
//     starts a hotfix run with no human in the loop until the plan gate);
//   - one WARN line per missing dependency (database, GitHub App, delivery
//     store) names what the ingress cannot do without it.
func wireAlertTrigger(cfg *server.Config, ac alertTriggerConfig, pool *pgxpool.Pool, logger *slog.Logger) {
	cfg.AlertReplayWindow = ac.Window
	if ac.Sources.Len() == 0 {
		return
	}
	cfg.AlertSources = ac.Sources
	if pool != nil {
		cfg.AlertIncidents = alerttrigger.NewPostgresStore(pool)
	}
	if cfg.GitHub != nil {
		cfg.AlertSpecSource = githubScheduleSpecSource{gh: cfg.GitHub}
	}
	logger.Info("alert trigger ingress configured",
		slog.String("route", "POST /v0/triggers/alert"),
		slog.String("sources", strings.Join(ac.Sources.IDs(), ",")),
		slog.Duration("replay_window", ac.Window))
	if ids := ac.Sources.AutoStartIDs(); len(ids) > 0 {
		logger.Warn("alert trigger AUTO-START ENABLED: a verified alert from these sources starts a hotfix run on its filed incident issue without a human request (the run still stops at every gate)",
			slog.String("auto_start_sources", strings.Join(ids, ",")))
	}
	if pool == nil {
		logger.Warn("alert sources configured but no database (FISHHAWKD_DATABASE_URL); POST /v0/triggers/alert will respond 503 alert_store_unconfigured — the dedup ledger is Postgres-only")
	}
	if cfg.GitHub == nil {
		logger.Warn("alert sources configured but the GitHub App is unconfigured; POST /v0/triggers/alert will respond 503 alert_store_unconfigured — incident issues are filed through the App")
	}
	if cfg.WebhookDeliveries == nil {
		logger.Warn("alert sources configured but no webhook delivery store; POST /v0/triggers/alert will respond 503 alert_store_unconfigured — the replay nonce lives there")
	}
}

// scheduledRunStarter adapts Server.StartScheduledRun to scheduler.RunStarter:
// it translates the scheduler's StartRequest into server.ScheduledRunParams
// and the server's classified outcome back. The two kind vocabularies are
// mapped EXPLICITLY; a server kind this adapter does not know is returned as
// an error, which the scheduler treats as transient (logged, retried next
// tick) rather than guessing a definitive outcome for the window.
type scheduledRunStarter struct {
	start scheduledRunStartFunc
}

func (a scheduledRunStarter) StartScheduledRun(ctx context.Context, req scheduler.StartRequest) (scheduler.StartOutcome, error) {
	out, err := a.start(ctx, server.ScheduledRunParams{
		Repo:           req.Repo,
		WorkflowID:     req.WorkflowID,
		WorkflowSHA:    req.WorkflowSHA,
		WorkflowSpec:   req.WorkflowSpec,
		IdempotencyKey: req.IdempotencyKey,
		IssueNumber:    req.IssueNumber,
		RunnerKind:     req.RunnerKind,
	})
	if err != nil {
		return scheduler.StartOutcome{}, err
	}
	var kind scheduler.OutcomeKind
	switch out.Kind {
	case server.ScheduledStartStarted:
		kind = scheduler.OutcomeStarted
	case server.ScheduledStartAlreadyStarted:
		kind = scheduler.OutcomeAlreadyStarted
	case server.ScheduledStartRefused:
		kind = scheduler.OutcomeRefused
	default:
		return scheduler.StartOutcome{}, fmt.Errorf("scheduled run start: unrecognized outcome kind %q (status %d)", out.Kind, out.Status)
	}
	so := scheduler.StartOutcome{Kind: kind, Code: out.Code, Message: out.Message, Status: out.Status}
	if out.RunID != uuid.Nil {
		so.RunID = out.RunID.String()
	}
	return so, nil
}

// schedulerSnapshotSource adapts scheduler.Ticker's snapshot to
// server.ScheduleSource (cfg.Schedules), the read seam behind
// GET /v0/schedules and fishhawk_list_schedules. The deployment-level
// RunnerKind is reported even for a repository the scheduler does not scan,
// so the local-runner dispatch note still renders there.
//
// Not carried: WorkflowSnapshot.ScheduleError. The wire shape has no slot for
// it, and it is defence in depth only — spec.ParseBytes validates every
// schedule (validateSchedule) before the ticker evaluates it, so an
// unparseable schedule surfaces as the repository's SpecError instead.
type schedulerSnapshotSource struct {
	ticker *scheduler.Ticker
}

func (s schedulerSnapshotSource) ScheduleSnapshot(repo string) (server.ScheduleSnapshot, bool) {
	out := server.ScheduleSnapshot{RunnerKind: s.ticker.RunnerKind}
	snap, ok := s.ticker.SnapshotFor(repo)
	if !ok {
		return out, false
	}
	out.LastTickAt = snap.LastTickAt
	out.SpecError = snap.SpecError
	out.Schedules = make([]server.ScheduleEntry, 0, len(snap.Schedules))
	for _, w := range snap.Schedules {
		e := server.ScheduleEntry{
			WorkflowID:         w.WorkflowID,
			Cron:               w.Cron,
			Timezone:           w.Timezone,
			Issue:              w.Issue,
			CurrentWindowStart: w.CurrentWindowStart,
			NextDueAt:          w.NextDueAt,
		}
		if lo := w.LastOutcome; lo != nil {
			e.LastOutcome = &server.ScheduleOutcome{
				Kind:        scheduleOutcomeKindForWire(lo.Kind),
				WindowStart: lo.WindowStart,
				RunID:       lo.RunID,
				Code:        lo.Code,
				Message:     lo.Message,
				At:          lo.At,
			}
		}
		out.Schedules = append(out.Schedules, e)
	}
	return out, true
}

// scheduleOutcomeKindForWire maps the scheduler's outcome vocabulary onto the
// server's ScheduleOutcome.Kind constants explicitly, so a rename on either
// side is a compile-visible or test-visible break rather than a silent string
// drift. An unknown kind passes through verbatim (visibility, not a gate).
func scheduleOutcomeKindForWire(k scheduler.OutcomeKind) string {
	switch k {
	case scheduler.OutcomeStarted:
		return server.ScheduleOutcomeKindStarted
	case scheduler.OutcomeAlreadyStarted:
		return server.ScheduleOutcomeKindAlreadyStarted
	case scheduler.OutcomeRefused:
		return server.ScheduleOutcomeKindRefused
	case scheduler.OutcomeTransientError:
		return server.ScheduleOutcomeKindTransientError
	default:
		return string(k)
	}
}

// campaignOperatorIdentity builds the in-process Identity the campaign
// auto-driver (E25.6 / ADR-047) acts under when it takes a delegated gate
// action via Server.AutoDriveRunGate. The subject is the stable operator-agent
// attribution (operatorrole.CampaignActorSubject, stamped audit.ActorAgent) and
// the scope set is the gate-action write scopes the handlers enforce. TokenID
// is set NON-empty so the handler scope check applies the same gate it applies
// to an HTTP bearer token (scope-acceptance parity) rather than the
// cookie-session bypass — the in-process actor must HOLD the scopes.
func campaignOperatorIdentity() server.Identity {
	return server.Identity{
		Subject: operatorrole.CampaignActorSubject,
		TokenID: "operator-agent-campaign",
		Scopes:  operatorrole.CampaignActorScopes(),
	}
}

// githubAutoMerger is the GITHUB-FAMILY LEAF of server.ForgeMerger (E45.47 /
// #3464): may_merge dispatches a github-family run's pull request through
// githubclient.QueueMerge (a head-pinned dispatch is one synchronous REST merge
// carrying sha, never an auto-merge, #4676; an unpinned one queues GitHub's
// auto-merge), with the run's resolved merge method
// (server.ResolveRunMergeMethod — absent = squash, E93.2 / #4658), and the existing webhook /
// resolveReviewStageOnMerge path settles the review stage. Fails before any
// HTTP call when the run lacks the installation id or PR url the merge needs.
// server.ForgeMerger delegates github-family runs here byte-for-byte and routes
// every other forge family through the registry instead; newForgeMerger wraps
// this leaf.
type githubAutoMerger struct {
	gh *githubclient.Client
}

// newForgeMerger builds the forge-RESOLVED merge seam (server.ForgeMerger,
// E45.47 / #3464) every GitHubMerger binding uses so a GitLab run reaches the
// merge the GitHub-only bindings previously refused it. When gh is non-nil the
// github-family leaf is a githubAutoMerger over it; when gh is nil the leaf is a
// NIL INTERFACE (never githubAutoMerger{gh: nil}, which is a non-nil interface
// that panics on a github-family merge) so a github-family merge fails closed
// with an explicit error. Resolver is left nil (forge.Get), late-bound per
// merge call, so a gitlab forge registered later in startup is still found.
func newForgeMerger(gh *githubclient.Client) server.GitHubMerger {
	if gh == nil {
		return server.ForgeMerger{}
	}
	return server.ForgeMerger{GitHub: githubAutoMerger{gh: gh}}
}

// mergeReconcilerForgeAvailable reports whether the merge reconciler has at
// least one forge to poll (E45.47 / #3464): a GitHub client for github-family
// runs, or a registered GitLab forge for gitlab-family runs. Pure, so the
// startup gate is table-testable.
func mergeReconcilerForgeAvailable(gh *githubclient.Client, gl *forgegitlab.Forge) bool {
	return gh != nil || gl != nil
}

// bindGitLabOnlyGateMerger builds the GitLab-only fallback GateMerger binding
// (E45.47 / #3464): a GitLab-only deployment (no GitHub App / stub configured,
// so the earlier startup blocks left GateMerger unbound) binds the
// forge-resolved merge seam with a NIL github leaf so a GitLab run can still
// reach may_merge. bound=true iff current == nil && gl != nil, in which case
// the returned merger is newForgeMerger(nil) — a github-family run routed
// through it fails closed with an explicit "no github merge client" error
// rather than panicking. Pure, so the binding decision is table-testable
// without constructing the surrounding several-hundred-line config assembly.
func bindGitLabOnlyGateMerger(current server.GitHubMerger, gl *forgegitlab.Forge) (merger server.GitHubMerger, bound bool) {
	if current == nil && gl != nil {
		return newForgeMerger(nil), true
	}
	return nil, false
}

// mergeReconcilerPollSources builds the merge-status reconciler's two poll
// sources (mergereconciler.Ticker.PRGetter / ForgeResolver) from the
// GitHub-App config. PRGetter is left a NIL INTERFACE (never a typed-nil
// *githubclient.Client, which would be a non-nil interface that dispatches a
// nil) when gh == nil, so a GitLab-only deployment's github-family resolvePoll
// skips cleanly rather than panicking on the first GetPullRequest dispatch.
// The resolver is always forge.Get — it serves every non-github family
// (E45.47 / #3464) and is late-bound per poll, so a gitlab forge registered
// later in startup is still found. Pure, so the wiring is table-testable.
func mergeReconcilerPollSources(gh *githubclient.Client) (mergereconciler.PRGetter, func(string) (forge.Forge, error)) {
	var prGetter mergereconciler.PRGetter
	if gh != nil {
		prGetter = gh
	}
	return prGetter, forge.Get
}

// githubAutoMerger also implements the optional server.HeadPinnedMerger the
// merge queue's merge-on-pass consumes (ADR-093 D3, E87.5 / #4296).
var _ server.HeadPinnedMerger = githubAutoMerger{}

// githubAutoMerger also implements the optional server.MergeMethodPolicyReader
// ForgeMerger's merge-method attribution consumes (E93.2 / #4658).
var _ server.MergeMethodPolicyReader = githubAutoMerger{}

// AllowedMergeMethods reads the run's repository merge-method settings
// (githubclient.AllowedMergeMethods, one GraphQL query on the run's
// installation token) for ForgeMerger's best-effort refusal attribution. It
// fails before any HTTP call on the same missing installation id / PR url
// mergeTarget refuses.
func (m githubAutoMerger) AllowedMergeMethods(ctx context.Context, runRow *runpkg.Run) (forge.AllowedMergeMethods, error) {
	scope, repo, _, err := m.mergeTarget(runRow)
	if err != nil {
		return forge.AllowedMergeMethods{}, err
	}
	return m.gh.AllowedMergeMethods(ctx, scope, repo)
}

// mergeTarget resolves the run's GitHub merge target — the installation scope,
// repo and PR number — failing closed before any HTTP call when the run lacks
// the installation id or a parseable PR url. Shared by MergePullRequest and
// MergePullRequestAtHead.
func (githubAutoMerger) mergeTarget(runRow *runpkg.Run) (forge.CredentialScope, forge.RepoRef, int, error) {
	if runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return forge.CredentialScope{}, forge.RepoRef{}, 0, fmt.Errorf("campaign auto-merge: run %s has no installation id", runRow.ID)
	}
	if runRow.PullRequestURL == nil || *runRow.PullRequestURL == "" {
		return forge.CredentialScope{}, forge.RepoRef{}, 0, fmt.Errorf("campaign auto-merge: run %s has no pull request url", runRow.ID)
	}
	repo, number, err := parseCampaignPRURL(*runRow.PullRequestURL)
	if err != nil {
		return forge.CredentialScope{}, forge.RepoRef{}, 0, fmt.Errorf("campaign auto-merge: %w", err)
	}
	return forge.FromGitHubInstallationID(*runRow.InstallationID), repo, number, nil
}

// MergePullRequestAtHead is the head-pinned merge-on-pass leaf (ADR-093 D3,
// E87.5 / #4296): a SYNCHRONOUS REST merge with the run's resolved merge method
// (E93.2 / #4658) whose body carries sha, so
// GitHub refuses (409 -> forge.ErrMergeConflict) a head that moved after the
// queue verified it. It NEVER calls EnableAutoMerge and never takes the
// readiness check or the unpinned ladder MergePullRequest uses: a queued auto-merge waits on
// checks while the base may move, which would merge a tree the queue never
// verified against the current base.
func (m githubAutoMerger) MergePullRequestAtHead(ctx context.Context, runRow *runpkg.Run, headSHA string) error {
	mm, err := server.ResolveRunMergeMethod(runRow)
	if err != nil {
		return err
	}
	scope, repo, number, err := m.mergeTarget(runRow)
	if err != nil {
		return err
	}
	return m.gh.MergePullRequestAtHead(ctx, scope, repo, number, mm.Method, headSHA)
}

// MergePullRequest is the github-family GitHubMerger leaf (inline merge_run
// and the delegated may_merge arm). The dispatch lives in
// githubclient.QueueMerge (#4641), so it is one tested production function.
// headSHA is the head the merge-candidate gate admitted:
//
//   - non-empty is a HEAD-PINNED dispatch and NEVER arms an auto-merge
//     (#4676): a readiness GET (the head must still be headSHA and
//     mergeable_state clean or has_hooks), then ONE synchronous REST merge
//     carrying sha. A moved head surfaces as forge.ErrMergeConflict, a
//     not-ready PR as forge.ErrPullRequestNotMergeReady (nothing sent), and
//     unstable as forge.ErrPullRequestUnstableStatus;
//   - empty keeps the unpinned ladder: queue auto-merge, fall back to a
//     synchronous REST merge ONLY on the clean-status class, never on the
//     UNSTABLE-status class (#2717).
//
// Both arms carry the run's resolved merge method (server.ResolveRunMergeMethod,
// E93.2 / #4658). The webhook / resolveReviewStageOnMerge path settles the
// review stage on the merge.
func (m githubAutoMerger) MergePullRequest(ctx context.Context, runRow *runpkg.Run, headSHA string) error {
	mm, err := server.ResolveRunMergeMethod(runRow)
	if err != nil {
		return err
	}
	scope, repo, number, err := m.mergeTarget(runRow)
	if err != nil {
		return err
	}
	return m.gh.QueueMerge(ctx, scope, repo, number, mm.Method, headSHA)
}

// parseInstallationHostAllowlist splits a comma-separated
// FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST value into normalized (trimmed,
// lower-cased, empties dropped) host entries for
// githubapp.Client.AllowedInstallationHosts (E44.15 / #2093). An empty or
// all-whitespace value yields nil, which leaves the allowlist unset — the
// default scheme/parse-only posture.
// gitLabProjectRegistryQueries is the query surface gitLabProjectRegistry
// needs. *accountdb.Queries (accountdb.New(pool)) satisfies it.
type gitLabProjectRegistryQueries interface {
	GetInstallationByRef(ctx context.Context, arg accountdb.GetInstallationByRefParams) (accountdb.Installation, error)
	GetAccount(ctx context.Context, id uuid.UUID) (accountdb.Account, error)
}

// gitLabProjectRegistry is the production webhook.GitLabProjectAuthorizer:
// it answers the dispatcher's "is this project one we were authorized to act
// on?" from the ADR-057 tenancy tables rather than from the payload.
//
// A GitLab delivery is authenticated by a shared X-Gitlab-Token with no HMAC
// over the body, so the project it names is untrusted. Authorization is
// therefore an OPERATOR decision recorded in the database: an installations row
// (provider 'gitlab', installation_ref 'gitlab:<project_id>') pointing at the
// account that owns it. Both halves of the payload identity are bound:
//
//  1. the credential ref must resolve to a registered gitlab installation, and
//  2. the project path must equal that installation's recorded project_path
//     EXACTLY, byte for byte.
//
// Requiring (2) is what stops a registered project id from being paired with
// some OTHER project's path: the two selectors address different projects (the
// ref picks the credential and the pipeline target, the path picks the project
// the workflow spec is read from), so binding only the ref would still leave
// the spec read steerable.
//
// (2) is EXACT since E45.26 / #2877. It was previously NAMESPACE-level — the
// path's first segment compared against the account_key — which admitted a
// registered 'gitlab:4242' under account 'acme' paired with any 'acme/*' path,
// leaving the spec read steerable to a sibling project inside the tenant.
// Comparison is case-SENSITIVE: GitLab canonicalises project path case, so a
// case difference means the payload does not name the recorded project.
//
// The namespace comparison is RETAINED alongside the exact compare as a tenancy
// invariant, and it is NOT redundant: the write path validates that a recorded
// path's namespace equals its account's key, but a row written BEFORE that
// validation existed (the hand-written SQL docs/deploy/gitlab.md used to
// prescribe), or one whose account was re-keyed afterwards, can carry a path
// outside its account's namespace. The exact compare would admit such a row —
// recorded and payload paths agree — while the tenancy invariant it violates
// does not hold. The namespace check refuses it.
//
// A row recording NO project path (NULL, or an empty string — a *string has
// three states and two of them are unbound) is the shape every installation
// registered before migration 0078 has. It REFUSES with
// webhook.ErrGitLabProjectPathUnbound rather than falling back to the old
// namespace-only admit, so the dispatcher can name the condition in the audit
// and point the operator at re-registration. Falling back would preserve
// exactly the steering this change closes.
//
// A missing row is a REFUSAL (false, nil); a query fault is an ERROR the
// dispatcher also fails closed on. Neither ever admits.
type gitLabProjectRegistry struct {
	q gitLabProjectRegistryQueries
}

func (r gitLabProjectRegistry) AuthorizedGitLabProject(ctx context.Context, credentialRef, projectPath string) (bool, error) {
	if r.q == nil || credentialRef == "" || projectPath == "" {
		return false, nil
	}
	owner, _, ok := strings.Cut(projectPath, "/")
	if !ok || owner == "" {
		return false, nil
	}
	inst, err := r.q.GetInstallationByRef(ctx, accountdb.GetInstallationByRefParams{
		Provider:        "gitlab",
		InstallationRef: credentialRef,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	acct, err := r.q.GetAccount(ctx, inst.AccountID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	// The retained tenancy invariant: the payload path must live in the owning
	// account's namespace, whatever the installation recorded.
	if acct.AccountKey != owner {
		return false, nil
	}
	// Fail closed on an unbound row rather than degrading to the pre-#2877
	// namespace-only admit. NULL and empty are both unbound.
	if inst.ProjectPath == nil || strings.TrimSpace(*inst.ProjectPath) == "" {
		return false, webhook.ErrGitLabProjectPathUnbound
	}
	return strings.TrimSpace(*inst.ProjectPath) == projectPath, nil
}

var _ webhook.GitLabProjectAuthorizer = gitLabProjectRegistry{}

func parseInstallationHostAllowlist(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// devTraceStoreSourceFixtures / devTraceStoreSourceKnob name the knob that
// selected the in-memory trace store, for the boot line.
const (
	devTraceStoreSourceFixtures = "dev fixtures"
	devTraceStoreSourceKnob     = "dev trace store"
)

// resolveDevTraceStore picks the trace store a dev knob implies (E72.2 /
// #3326, extended E45.76 / #3601): tracestore.NewMem() with selected=true iff
// EITHER --dev-fixtures or --dev-trace-store is on, no S3 bucket is
// configured, and nothing else already wired a store; otherwise current is
// returned unchanged with selected=false. The boolean is what the boot log
// keys on — a non-nil return alone cannot distinguish a freshly minted dev
// store from a passthrough of an already-wired one.
//
// source names WHICH knob selected it, so the boot line can say so: a daemon
// that lost its trace bundles on restart must be able to tell an operator
// which flag put it in that posture. --dev-fixtures wins when both are set,
// because that daemon is in dev mode either way and the fixtures surface is
// the louder fact. Empty on the passthrough arm.
//
// Pure so serve_test can table it without booting.
func resolveDevTraceStore(devFixtures, devTraceStore bool, s3Bucket string, current tracestore.Storage) (resolved tracestore.Storage, source string, selected bool) {
	if (devFixtures || devTraceStore) && s3Bucket == "" && current == nil {
		if devFixtures {
			return tracestore.NewMem(), devTraceStoreSourceFixtures, true
		}
		return tracestore.NewMem(), devTraceStoreSourceKnob, true
	}
	return current, "", false
}

// devModeBootWarning renders the one-line dev-mode consequence WARN
// (E45.76 / #3601), keyed on the SAME predicate as
// server.devModeActive(): dev mode IS the presence of a mounted dev
// surface. warn is false when neither is mounted, so a production
// daemon's boot output is byte-identical to before this change — the
// daemon must never warn about a denial it is not applying.
//
// The message names every dev-mode consequence in one place, because
// today an operator learns the forge-write denial only by reading
// runner/cmd/fishhawk-runner/forgewrites.go. It closes with the remedy
// split: the durable store first, the ephemeral one second.
//
// Pure so serve_test can table all four modes without booting.
func devModeBootWarning(fixturesMounted, stubForgeMounted bool) (msg string, warn bool) {
	var surfaces []string
	if fixturesMounted {
		surfaces = append(surfaces, "dev_fixtures")
	}
	if stubForgeMounted {
		surfaces = append(surfaces, "dev_stub_forge")
	}
	if len(surfaces) == 0 {
		return "", false
	}
	return "DEV MODE ACTIVE (" + strings.Join(surfaces, ", ") + " mounted): forge writes are DENIED " +
		"(no branch push, no pull/merge request opened), host-dispatch is refused for every caller with " +
		"403 host_dispatch_refused_dev_mode, and /healthz advertises dev_mode: true. If you enabled a dev " +
		"surface only to get a trace store, use FISHHAWKD_S3_BUCKET (`make s3-init`) for a durable store, " +
		"or --dev-trace-store for an EPHEMERAL in-memory one WITHOUT the forge-write denial", true
}

// devStubForgeWiring is what resolveDevStubForge hands runServe: whether the
// stub is on, and the webhook secret each receiver must be configured with
// (the operator's value when supplied, else the stub's fixed dev constant —
// the *Defaulted flags say which, for the boot log).
type devStubForgeWiring struct {
	Enabled                      bool
	GitHubWebhookSecret          string
	GitHubWebhookSecretDefaulted bool
	GitLabWebhookSecret          string
	GitLabWebhookSecretDefaulted bool
}

// resolveDevStubForge decides the dev stub forge posture (E72.3 / #3327).
// Disabled returns the zero value: nothing changes. Enabled with a
// configured GitHub App id OR GitLab token is refused with an error the
// caller turns into exitFailure — the stub replaces cfg.GitHub and the
// gitlab forge registration wholesale, so a real credential beside it
// would be silently unused and the operator could not tell which forge a
// delivery reached. Otherwise the resolved receiver secrets are returned:
// the operator's when non-empty, else stub.GitHubWebhookSecret /
// stub.GitLabWebhookToken, so both receivers come up without the operator
// minting throwaway secrets. Pure so serve_test can table it without
// booting.
func resolveDevStubForge(enabled bool, githubAppID, gitlabToken, githubSecret, gitlabSecret string) (devStubForgeWiring, error) {
	if !enabled {
		return devStubForgeWiring{}, nil
	}
	if githubAppID != "" || gitlabToken != "" {
		return devStubForgeWiring{}, errors.New("--dev-stub-forge cannot coexist with a configured GitHub App or GitLab token" +
			" (unset FISHHAWKD_GITHUB_APP_ID / FISHHAWKD_GITLAB_TOKEN, or drop --dev-stub-forge)")
	}
	w := devStubForgeWiring{Enabled: true, GitHubWebhookSecret: githubSecret, GitLabWebhookSecret: gitlabSecret}
	if w.GitHubWebhookSecret == "" {
		w.GitHubWebhookSecret = stub.GitHubWebhookSecret
		w.GitHubWebhookSecretDefaulted = true
	}
	if w.GitLabWebhookSecret == "" {
		w.GitLabWebhookSecret = stub.GitLabWebhookToken
		w.GitLabWebhookSecretDefaulted = true
	}
	return w, nil
}

// envOrBool resolves a boolean env var via strconv.ParseBool so the operator-
// friendly forms (1, t, T, TRUE, True as well as their false counterparts) are
// honoured, not only the exact string "true" (#2486 fix-up). The old
// `== "true"` comparison silently disabled grounding for FISHHAWKD_REVIEW_GROUNDING=1
// or =TRUE — a footgun for a boolean env var. An unset or UNRECOGNIZED value
// falls back to def (matching every other envOr* helper, which ignore an
// unparseable value rather than aborting boot).
func envOrBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

// parseReviewerEnvPassthrough splits a comma-separated
// FISHHAWKD_REVIEWER_ENV_PASSTHROUGH value into trimmed, empties-dropped
// environment variable NAMES (#2486). Case is preserved — env var names are
// case-sensitive, so unlike the host allowlist this must not lower-case. An
// empty or all-whitespace value yields nil (only the built-in allow-list).
func parseReviewerEnvPassthrough(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// parseCampaignPRURL splits a GitHub PR html_url into its repo ref and number.
// Mirrors mergereconciler.parsePRURL (kept local to avoid importing that
// package for one helper).
func parseCampaignPRURL(prURL string) (forge.RepoRef, int, error) {
	s := strings.TrimSpace(prURL)
	for _, prefix := range []string{"https://github.com/", "http://github.com/"} {
		s = strings.TrimPrefix(s, prefix)
	}
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return forge.RepoRef{}, 0, fmt.Errorf("not a github PR html_url: %q", prURL)
	}
	owner, name, num := parts[0], parts[1], parts[3]
	if owner == "" || name == "" {
		return forge.RepoRef{}, 0, fmt.Errorf("PR url missing owner/name: %q", prURL)
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return forge.RepoRef{}, 0, fmt.Errorf("PR url has non-numeric number %q: %q", num, prURL)
	}
	return forge.RepoRef{Owner: owner, Name: name}, n, nil
}

// campaignGateActor adapts *server.Server to campaigndriver.GateActor: it drives
// a run gate via Server.DriveCampaignRunGate (which wraps AutoDriveRunGate)
// under the campaign operator identity, dispatching may_merge through the
// GitHub merge client (githubAutoMerger: head-pinned = one synchronous merge,
// never an auto-merge, #4676). The outcome translation lives in
// DriveCampaignRunGate (E88.4 / #4528), so this adapter only delegates.
type campaignGateActor struct {
	srv    *server.Server
	id     server.Identity
	merger server.GitHubMerger
}

// DriveRunGate satisfies the base campaigndriver.GateActor seam (no campaign
// override — the run resolves on its own workflow contract).
func (a campaignGateActor) DriveRunGate(ctx context.Context, runRow *runpkg.Run) (campaigndriver.GateActionOutcome, error) {
	return a.DriveRunGateWithCampaign(ctx, runRow, nil)
}

// DriveRunGateWithCampaign satisfies the campaign-aware extension
// (campaigndriver.CampaignGateActor): it threads the owning campaign's
// operator_agent override bytes (E25.12 / #1451) into DriveCampaignRunGate.
func (a campaignGateActor) DriveRunGateWithCampaign(ctx context.Context, runRow *runpkg.Run, campaignOverride []byte) (campaigndriver.GateActionOutcome, error) {
	return a.srv.DriveCampaignRunGate(ctx, runRow, a.id, a.merger, campaignOverride)
}

// newCampaignGateActor builds the campaigndriver.GateActor that auto-acts on
// each run gate under the campaign operator identity (E25.6 / ADR-047), or
// returns nil — the driver then runs OBSERVE-ONLY — when the GitHub client is
// unconfigured. The merge knob needs a GitHub client to dispatch the merge; with
// no client the actor could not honour a delegated may_merge, so rather than
// auto-act on the other knobs while silently dropping merges we fail the whole
// actor closed and leave every gate parked for the human operator-agent.
// campaignDriverStartDecision already refuses to start the driver without a
// GitHub client, so in practice this returns a live actor whenever the driver
// runs; the nil path is the defensive fail-closed contract.
func newCampaignGateActor(cfg server.Config, srv *server.Server, logger *slog.Logger) campaigndriver.GateActor {
	if cfg.GitHub == nil {
		logger.Warn("campaign auto-drive disabled: GitHub merge client unconfigured; driver runs observe-only")
		return nil
	}
	return campaignGateActor{
		srv:    srv,
		id:     campaignOperatorIdentity(),
		merger: newForgeMerger(cfg.GitHub),
	}
}

// advanceFuncFor wraps the orchestrator's Advance method as a plain
// `func(ctx, runID) error` so the SLA + dispatch-watchdog tickers
// can depend on the behaviour without forcing their packages to
// import orchestrator.Outcome. Returns nil when the orchestrator
// is unconfigured — the tickers tolerate a nil Advance and fall
// back to "fail the stage and log the run-state gap."
func advanceFuncFor(o *orchestrator.Orchestrator) func(ctx context.Context, runID uuid.UUID) error {
	if o == nil {
		return nil
	}
	return func(ctx context.Context, runID uuid.UUID) error {
		_, err := o.Advance(ctx, runID)
		return err
	}
}

// newLogger returns a slog logger writing JSON to logSink with the
// service / version pair pre-attached.
func newLogger(logSink io.Writer) *slog.Logger {
	logger := slog.New(slog.NewJSONHandler(logSink, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger = logger.With(
		slog.String("service", "fishhawkd"),
		slog.String("version", version.Version),
	)
	slog.SetDefault(logger)
	return logger
}

// pushDrainTimeout bounds the shutdown drain of the push dispatcher (#2292).
const pushDrainTimeout = 15 * time.Second

// buildPushDispatcher constructs the push-notification dispatcher from the
// FISHHAWKD_NOTIFY_* environment (#2292). No sink configured → (nil, nil),
// leaving behaviour identical to a build without push. A half- or
// mis-configured sink (including a webhook URL without its REQUIRED secret)
// → a non-nil error naming the env var and the problem, never the value.
// A non-empty set logs one INFO naming the sink KINDS only. Failure rows are
// appended to auditRepo by issuecomment.PushOutcomeRecorder (nil-tolerant).
func buildPushDispatcher(getenv func(string) string, auditRepo audit.Repository, logger *slog.Logger) (*pushnotify.Dispatcher, error) {
	sinks, err := pushnotify.SinksFromEnv(getenv)
	if err != nil {
		return nil, fmt.Errorf("push notifications: %w", err)
	}
	if len(sinks) == 0 {
		return nil, nil
	}
	d := pushnotify.NewDispatcher(sinks, pushnotify.Options{
		OnOutcome: issuecomment.PushOutcomeRecorder(auditRepo, nil, logger),
		Logger:    logger,
	})
	logger.Info("push notifications enabled", slog.Any("sinks", d.SinkNames()), slog.String("ref", "#2292"))
	return d, nil
}

// closePushDispatcher drains and stops d under ONE overall deadline. A nil
// dispatcher is a no-op; a missed deadline is logged, never fatal.
func closePushDispatcher(d *pushnotify.Dispatcher, timeout time.Duration, logger *slog.Logger) {
	if d == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := d.Close(ctx); err != nil {
		logger.Warn("push notification drain did not finish before the shutdown deadline",
			slog.String("error", err.Error()), slog.Int64("abandoned_deliveries", d.Abandoned()))
	}
}

// crewResponderRegistry builds the production crew-consult responder registry
// (E77.8 / #3742): the deterministic historian under crewmessage.RoleHistorian
// and NOTHING else. Extracted as a package helper so the SHIPPED wiring is
// pinned behaviourally by TestCrewResponderRegistry_RegistersHistorian — a
// config-shaped change the scope-completeness gate cannot decide, and one a
// comment-only touch of this file would otherwise satisfy.
//
// A nil index is REFUSED rather than silently registering nothing: the caller
// would then start with an empty registry that looks wired, and every consult
// would answer 422 with no operator signal that the index was missing.
func crewResponderRegistry(index *decisionindex.Store) (server.CrewResponderRegistry, error) {
	if index == nil {
		return server.CrewResponderRegistry{}, errors.New("crew responder registry: the decision index is required to register the historian responder")
	}
	historian, err := server.NewHistorianResponder(index)
	if err != nil {
		return server.CrewResponderRegistry{}, err
	}
	return server.NewCrewResponderRegistry(map[crewmessage.Role]server.CrewResponder{
		crewmessage.RoleHistorian: historian,
	})
}

// stallWatchConfigError validates the --stall-watch-* durations through the
// ticker's own Validate, so the boot refusal and the ticker agree (#5497).
func stallWatchConfigError(threshold, interval, lookback time.Duration) error {
	noop := func(context.Context, stallwatch.Params) (stallwatch.Report, error) { return stallwatch.Report{}, nil }
	return (&stallwatch.Ticker{FailedStages: noop, Children: noop, MergeBase: noop,
		Threshold: threshold, Interval: interval, Lookback: lookback}).Validate()
}

// stallWatchScanner adapts a server stall scan to the stallwatch.Scanner
// signature; stallwatch does not import server.
func stallWatchScanner(scan func(context.Context, server.StallScanParams) (server.StallScanReport, error)) stallwatch.Scanner {
	return func(ctx context.Context, p stallwatch.Params) (stallwatch.Report, error) {
		r, err := scan(ctx, server.StallScanParams{Threshold: p.Threshold, Lookback: p.Lookback, Now: p.Now})
		return stallwatch.Report{Scanned: r.Scanned, Paged: r.Paged, Skipped: r.Skipped}, err
	}
}
