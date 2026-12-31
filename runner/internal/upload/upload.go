// Package upload is the runner's HTTP client for the backend's
// signing-key + trace endpoints. Two calls per run:
//
//  1. IssueKey → POST /v0/runs/{run_id}/signing-key returns the
//     Ed25519 keypair (the private half is delivered exactly once
//     and the runner must hold it in process memory only).
//  2. ShipTrace → POST /v0/runs/{run_id}/trace uploads the gzipped
//     bundle bytes with X-Fishhawk-Signature: hex(Ed25519(sha256
//     (body))).
//
// Auth on /trace IS the signature itself per the OpenAPI spec; auth
// on /signing-key is GitHub OIDC where the backend configures it, which
// IssueKey does not send yet; otherwise only the backend's own machine
// is served.
//
// Retries: ShipTrace retries on transient failures (5xx + network
// errors) with exponential backoff up to maxRetries. The endpoint
// is idempotent at the storage layer (content-addressed key + same
// bytes → no-op), so retries are safe.
package upload

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/runner/internal/reachability"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
)

// Default backoff parameters for ShipTrace. Public so tests can
// reach in and shrink them; production callers should leave the
// defaults alone.
var (
	DefaultMaxRetries = 3
	DefaultBackoff    = 500 * time.Millisecond
)

// TERMINAL-EGRESS retry budget (E68.7 / #2897). The short budget above is a
// BLIP budget: 3 retries at 500ms doubling is ~3.5s of sleep, which a lost
// progress tick can afford because the next tick supersedes it. The four
// POSTs that SETTLE a stage's outcome cannot — ShipTrace (the stage-completion
// POST), ShipPlan (the plan stage's settling artifact), ShipAcceptance (the
// acceptance stage's settling verdict, #4077) and ReportRunnerFailure (the
// reap-failure channel that is the only backstop when the trace POST itself is
// what failed). A lost one of those leaves the stage `running` forever (or,
// for an unshipped acceptance verdict, an agent-settled outcome the backend
// never sees), recoverable only via POST
// /v0/runs/{id}/stages/{id}/reap-failure.
// A `scripts/dev reload` / `post-merge` restarts fishhawkd for tens of
// seconds, so the blip budget cannot ride one out.
//
// The capped doubling series is 1,2,4,8,15,15,15,15 = 75s of sleep across 9
// attempts — bounded ON PURPOSE (#2897 rejects unbounded blocking) and
// comfortably longer than a five-binary rebuild plus a migration restart.
var (
	DefaultTerminalMaxRetries = 8
	DefaultTerminalBackoff    = 1 * time.Second
	DefaultTerminalBackoffCap = 15 * time.Second

	// DefaultTerminalEgressBudget bounds the COMBINED wall clock of the whole
	// terminal-egress phase, not each call in it. Without it the per-call
	// budgets STACK: a persistent outage would cost 75s in ShipTrace and then
	// another 75s in the ReportRunnerFailure fallback that ShipTrace's failure
	// triggers — ~150s of blocking for one outage. Since both calls ride out
	// the SAME outage window seconds apart, one shared deadline is also the
	// more faithful model: the phase gets ~90s total, whichever call spends it.
	DefaultTerminalEgressBudget = 90 * time.Second

	// DefaultTerminalEgressReserve is the tail of the phase WITHHELD from the
	// settling uploads (ShipTrace / ShipPlan / ShipAcceptance) and left for the
	// last-word ReportRunnerFailure report.
	//
	// Without it a shared deadline has a sharp edge: a ShipTrace that spends
	// the entire phase hands the fallback an ALREADY-EXPIRED context, so the
	// one channel that exists to stop the stage sitting `running` gets zero
	// real attempts — the stranding this whole change is about, reintroduced
	// by the fix for it. Reserving the tail keeps the COMBINED bound exactly
	// DefaultTerminalEgressBudget (nothing is added on top; the phase is
	// SPLIT) while guaranteeing the last word a usable slice.
	DefaultTerminalEgressReserve = 15 * time.Second
)

// PUSH-REPORT retry budget (ADR-141 D4 / #4870). The third budget, for exactly
// the three reports that write a qualifying push row: fixup_pushed,
// conflict_resolution_pushed and acceptance_scenarios_pushed. Their commit is
// already on the branch, and the backend now answers a retryable 503 with no
// row when it cannot confirm the head against the forge, so the blip budget's
// ~3.5s would lose the report to any short forge outage.
//
// The capped doubling series is 1,2,4,8,15 = 30s of sleep across 6 attempts,
// all inside DefaultPushReportBudget. The budget is REQUEST-LOCAL: it never
// reads, arms, spends or resets the shared terminal-egress phase, so an exhausted
// or rejected report leaves any later terminal call on the same Client its full
// budget. Re-posting after a 503 is safe: a 503 writes nothing, and a report the
// backend already admitted answers its replay idempotently.
var (
	DefaultPushReportMaxRetries = 5
	DefaultPushReportBackoff    = 1 * time.Second
	DefaultPushReportBackoffCap = 15 * time.Second
	DefaultPushReportBudget     = 45 * time.Second
)

// Errors callers may want to switch on. ErrSignatureRejected is
// the runner's signal to STOP retrying — the backend rejected the
// signature, retrying with the same bytes won't help.
var (
	ErrSignatureRejected = errors.New("upload: backend rejected signature")
	// ErrPlanInvalid surfaces when the backend's standard_v1 schema
	// validation rejects the plan body. Permanent at the protocol
	// layer — re-shipping the same bytes won't help; the agent's
	// output is bad.
	ErrPlanInvalid = errors.New("upload: plan rejected as schema-invalid")
	// ErrPullRequestInvalid surfaces when the backend rejects the
	// pull-request body for missing required fields or wrong shape.
	// Re-shipping the SAME bytes won't help, but the defect is
	// RUNNER-side (a wrong/missing wire field) and the run is
	// recoverable once it is fixed — so a call site must NOT infer a
	// non-retryable failure category from this sentinel alone. The
	// correct category depends on the path: on the held-commit resume
	// path (openHeldCommitPR) the body is runner-assembled and a retry
	// invokes no agent, so it is category C (retryable); on the
	// ordinary push path pushFailureCategory keeps it category B
	// because that body carries agent-authored text and a retry costs
	// a full agent pass (#2566).
	ErrPullRequestInvalid = errors.New("upload: pull-request rejected as invalid")
	// ErrLivePassBudgetExhausted is a pull-request upload that outlasted the bound
	// its first review_round_in_flight answer fixed (ADR-140 (#5047) D8). Nothing
	// moved, so the caller fails the stage retryably.
	ErrLivePassBudgetExhausted = errors.New("upload: live supplemental review pass outlasted its continuation bound")
	// ErrAcceptanceInvalid surfaces when the backend rejects the
	// acceptance verdict body (400 acceptance_invalid) — missing or
	// malformed fields per the ADR-049 evidence shape. Permanent at
	// the protocol layer: the agent's verdict is bad, not the network,
	// so the call site classifies it category-B (E31.7 / #1535).
	ErrAcceptanceInvalid = errors.New("upload: acceptance verdict rejected as invalid")
	// ErrAcceptanceTranscriptInvalid surfaces when the backend rejects the
	// acceptance transcript body (400 acceptance_transcript_invalid) — a
	// value outside the ingest grammar (E72.5 / #3329). Permanent at the
	// protocol layer; the call site logs acceptance_transcript_upload_failed
	// and ships the verdict WITHOUT a transcript ref (best-effort — a
	// transcript problem never changes the verdict outcome).
	ErrAcceptanceTranscriptInvalid = errors.New("upload: acceptance transcript rejected as invalid")
	// ErrAcceptanceBodyTooLarge surfaces when the backend refuses the
	// acceptance verdict body 413 body_too_large (E72.11 / #3447). Permanent
	// for THESE bytes, never retried; the concrete error is an
	// *AcceptanceBodyTooLargeError carrying the backend-declared
	// details.limit_bytes so the ship site can re-bound ONCE to the limit the
	// backend actually enforces (version skew in either direction) and
	// re-ship. A persistent 413 stays category-C at the call site but is
	// logged as the NAMED acceptance_verdict_unshipped event, so the
	// settled-outcome-unknown shape run 8b911565 stranded in is diagnosable
	// from the runner log alone.
	ErrAcceptanceBodyTooLarge = errors.New("upload: acceptance verdict rejected as too large")
	ErrAlreadyIssued          = errors.New("upload: signing key already issued for this run")
	// ErrSigningKeyLocalOnly means the backend issues signing keys only to
	// callers on its own machine. The text is fixed, so a caller may log it
	// without exposing the response.
	ErrSigningKeyLocalOnly = errors.New("the backend issues signing keys only to a runner on its own machine; " +
		"use its plain loopback URL (http://localhost:<port>) without a proxy; " +
		"GitHub Actions and other remote runners get no key yet, with or without OIDC verification")
	// ErrSigningKeyOIDCRequired means the backend verifies OIDC tokens on key
	// requests, and IssueKey sends none. Fixed text, as above.
	ErrSigningKeyOIDCRequired = errors.New("the backend requires an OIDC token for a signing key and this runner sends none yet; " +
		"run it on the backend's own machine, against a backend without OIDC verification; " +
		"GitHub Actions and other remote runners get no key yet, with or without OIDC verification")
	ErrNotFound = errors.New("upload: run or signing key not found")
	// ErrUnsupportedStage means the backend has no prompt template
	// for this stage type. Non-retryable; the runner should fail
	// the stage rather than guess.
	ErrUnsupportedStage = errors.New("upload: backend does not support this stage type")
	// ErrRetryNotApplicable is returned by RetryStage when the backend
	// responds 422 (retry_not_applicable). The stage's failure category
	// does not permit a retry (e.g., category-B). Non-retryable; the
	// runner should exit with the original failure.
	ErrRetryNotApplicable = errors.New("upload: retry not applicable for this stage")
	// ErrNoInstallation is returned by FetchInstallationToken when the
	// backend responds 400 (no_installation_for_run): the run has no
	// GitHub App installation attributed to it (a local / MCP-created
	// run on a repo with no App). Callers switch on this sentinel to
	// fall back to the operator's `gh` CLI token for push + PR (#713).
	ErrNoInstallation = errors.New("upload: run has no GitHub App installation")
	// ErrAmendmentBudgetExhausted is returned by RequestScopeAmendment when
	// the backend responds 422 (amendment_budget_exhausted): the stage has
	// already spent its per-stage scope-amendment budget (rows are counted,
	// so denied requests consume it too). Non-retryable within the stage;
	// the caller falls open to the un-amended scope (#2748).
	ErrAmendmentBudgetExhausted = errors.New("upload: stage scope-amendment budget exhausted")
	// ErrStageNotImplement is returned by RequestScopeAmendment when the
	// backend responds 409 (stage_not_implement): the run has no executing
	// implement stage to hang the amendment off. Non-retryable; the caller
	// falls open (#2748).
	ErrStageNotImplement = errors.New("upload: run has no executing implement stage")
	// ErrScopeAmendmentForbidden is returned by RequestScopeAmendment on a
	// 403 — the token is not run-bound, is cross-run, or lacks
	// write:scope-amendments. Non-retryable; the caller falls open (#2748).
	ErrScopeAmendmentForbidden = errors.New("upload: token may not request scope amendments for this run")
	// ErrAmendmentParkNotPending is returned by ShipPullRequest for an
	// OutcomeAmendmentPark report the backend refused 409 with the error code
	// amendment_park_not_pending (#5412): every amendment the runner saw
	// pending was decided between its detect fetch and the report, so there is
	// nothing to park on. ONLY that code maps here; every other 409 (for
	// example amendment_park_lost or amendment_park_ineligible) keeps the
	// generic status error, so a caller can tell "decided meanwhile" from
	// "refused".
	ErrAmendmentParkNotPending = errors.New("upload: amendment park refused: no scope amendment is still pending")
)

// OutcomeAmendmentPark is the /pull-request outcome a park-bound implement
// stage reports after its flagged trace upload (#5412). It MIRRORS the
// backend's outcomeAmendmentPark (backend/internal/server/amendment_park.go).
const OutcomeAmendmentPark = "amendment_park"

// codeAmendmentParkNotPending is the backend's 409 error code for an
// amendment park with no still-pending amendment (#5412). WIRE VALUE:
// byte-identical to the backend's errCodeAmendmentParkNotPending.
const codeAmendmentParkNotPending = "amendment_park_not_pending"

// Client wraps a net/http.Client with a base URL. Construct via
// New; tests can override HTTP and Backoff for determinism.
type Client struct {
	BaseURL string
	HTTP    *http.Client

	// MaxRetries caps retry attempts on retryable failures for every
	// non-terminal call except the three push reports, which ride the
	// PushReport* budget below. Zero means DefaultMaxRetries.
	MaxRetries int
	// Backoff is the initial delay before the first retry; each
	// subsequent retry doubles. Zero means DefaultBackoff.
	Backoff time.Duration
	// LivePassSettleAllowance is added to a live supplemental pass's remaining
	// lifetime when ShipPullRequest fixes its continuation bound (see
	// livePassContinuation). Zero means DefaultLivePassSettleAllowance.
	LivePassSettleAllowance time.Duration

	// TerminalMaxRetries / TerminalBackoff / TerminalBackoffCap override the
	// TERMINAL-EGRESS budget (see DefaultTerminalMaxRetries) used by
	// ShipTrace, ShipPlan, ShipAcceptance and ReportRunnerFailure. Zero means the
	// corresponding default, mirroring the MaxRetries/Backoff convention
	// exactly so tests can shrink them.
	TerminalMaxRetries int
	TerminalBackoff    time.Duration
	TerminalBackoffCap time.Duration
	// TerminalEgressBudget overrides the SHARED terminal-egress deadline and
	// TerminalEgressReserve the tail of it withheld for the last-word report
	// (see DefaultTerminalEgressBudget / DefaultTerminalEgressReserve). Zero
	// means the corresponding default.
	TerminalEgressBudget  time.Duration
	TerminalEgressReserve time.Duration

	// PushReportMaxRetries / PushReportBackoff / PushReportBackoffCap /
	// PushReportBudget override the request-local PUSH-REPORT budget (see
	// DefaultPushReportMaxRetries). Zero means the corresponding default.
	PushReportMaxRetries int
	PushReportBackoff    time.Duration
	PushReportBackoffCap time.Duration
	PushReportBudget     time.Duration

	// SpecProvisioners is ADR-160 D3's runner-side supply switch
	// (FISHHAWK_RUNNER_SPEC_PROVISIONERS, #5990): when true, FetchPrompt and
	// ShipPullRequest append CapabilitySpecProvisioner to the
	// RunnerCapabilitiesHeader value. The runner's client constructor sets it
	// from the launch environment; the zero value advertises nothing beyond
	// the static RunnerCapabilitiesValue(), so a client built without it is
	// never served a target.provision acceptance prompt (the server refuses
	// 409 spec_provisioner_capability_missing).
	SpecProvisioners bool

	// terminalEgressDeadline is the shared terminal-egress deadline as Unix
	// nanoseconds, armed by whichever terminal call OPENS the phase and
	// reused by every terminal call that joins it, then DISARMED (back to 0)
	// by the first terminal call that completes SUCCESSFULLY — a landed
	// upload proves the outage the phase bounds is over, so the next terminal
	// call opens a fresh phase instead of inheriting a spent one. An atomic
	// (rather than a mutex) keeps Client copy-safe under go vet's copylocks —
	// the type already embeds a noCopy, so a future value copy fails vet
	// loudly instead of silently splitting the phase in two.
	terminalEgressDeadline atomic.Int64
}

// New returns a Client pointed at baseURL with sensible defaults.
// baseURL must NOT have a trailing slash; the path-building code
// concatenates `/v0/...` directly.
func New(baseURL string) *Client {
	return &Client{
		BaseURL: baseURL,
		// 120s is defense-in-depth, NOT the real fix for the reviewer-
		// killed-at-60s bug (#584). The actual fix is server-side: the
		// backend now detaches advisory plan/implement review from the
		// upload request context (context.WithoutCancel) and runs it
		// asynchronously, so the review completes to its own
		// FISHHAWKD_PLAN_REVIEW_TIMEOUT budget regardless of when this
		// client disconnects. A gating-mode synchronous review can still
		// exceed any fixed client timeout. On a pull-request upload the
		// supplemental pass keeps running with the client gone, and a retry
		// answers review_round_in_flight until the pass settles (see
		// livePassContinuation); the ship then decides at GetByHash. Raising
		// the ceiling just keeps advisory uploads well under it and reduces
		// spurious gating retries.
		HTTP: &http.Client{Timeout: 120 * time.Second},
	}
}

// retryPolicy resolves the SHORT (blip) retry budget every non-terminal call
// other than a push report uses: a doubling backoff with no cap. Resolution
// lives here rather than being re-derived at each call site.
func (c *Client) retryPolicy() (maxRetries int, backoff time.Duration) {
	maxRetries = c.MaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	}
	backoff = c.Backoff
	if backoff == 0 {
		backoff = DefaultBackoff
	}
	return maxRetries, backoff
}

// terminalRetryPolicy resolves the TERMINAL-EGRESS retry budget: a CAPPED
// doubling backoff over a longer attempt count. See
// DefaultTerminalMaxRetries for why the four settling POSTs need it.
func (c *Client) terminalRetryPolicy() (maxRetries int, backoff, backoffCap time.Duration) {
	maxRetries = c.TerminalMaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultTerminalMaxRetries
	}
	backoff = c.TerminalBackoff
	if backoff == 0 {
		backoff = DefaultTerminalBackoff
	}
	backoffCap = c.TerminalBackoffCap
	if backoffCap == 0 {
		backoffCap = DefaultTerminalBackoffCap
	}
	return maxRetries, backoff, backoffCap
}

// pushReportRetryPolicy resolves the request-local PUSH-REPORT retry budget. See
// DefaultPushReportMaxRetries for why the three push reports need it.
func (c *Client) pushReportRetryPolicy() (maxRetries int, backoff, backoffCap time.Duration) {
	maxRetries = c.PushReportMaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultPushReportMaxRetries
	}
	backoff = c.PushReportBackoff
	if backoff == 0 {
		backoff = DefaultPushReportBackoff
	}
	backoffCap = c.PushReportBackoffCap
	if backoffCap == 0 {
		backoffCap = DefaultPushReportBackoffCap
	}
	return maxRetries, backoff, backoffCap
}

// pushReportEgressContext bounds one push report's whole retry loop. It derives
// from the caller's ctx, so the caller's earlier deadline or cancellation wins,
// and it touches no terminal-egress state, so it cannot arm, spend or reset the
// shared phase for unrelated work. The caller MUST defer the returned cancel.
func (c *Client) pushReportEgressContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := c.PushReportBudget
	if budget <= 0 {
		budget = DefaultPushReportBudget
	}
	return context.WithTimeout(ctx, budget)
}

// isPushReportOutcome reports whether outcome is one of the three reports that
// write a qualifying push row and so ride the push-report budget.
func isPushReportOutcome(outcome string) bool {
	switch outcome {
	case "fixup_pushed", "conflict_resolution_pushed", OutcomeAcceptanceScenariosPushed:
		return true
	}
	return false
}

// capBackoff doubles d and clamps it to backoffCap. A non-positive cap means
// uncapped doubling (the short budget's behavior).
func capBackoff(d, backoffCap time.Duration) time.Duration {
	d *= 2
	if backoffCap > 0 && d > backoffCap {
		return backoffCap
	}
	return d
}

// terminalEgressPhaseDeadline returns the ONE instant every terminal-egress
// call in the CURRENT phase shares (E68.7 / #2897, operator approval
// condition 1).
//
// The terminal call that OPENS the phase arms `now + budget`; every terminal
// call after it JOINS that instant until the phase is disarmed. So one outage's
// worst case is the budget ONCE, not a fresh budget per call — a ShipTrace and
// the ReportRunnerFailure fallback its failure triggers cannot stack two ~75s
// retry budgets into ~150s of blocking for one outage.
//
// The phase is disarmed by endTerminalEgressPhase on the first terminal call
// that SUCCEEDS, so joining is scoped to the outage window rather than to the
// Client's whole lifetime. Without that, a terminal call made later than the
// settling window after a SUCCESSFUL one — a plan stage whose ShipPlan lands
// instantly at T followed by a ShipTrace at T+80s, packing a large bundle in
// between — would inherit the original instant, receive an already-expired
// context, and lose its upload with ZERO attempts against a healthy backend:
// the exact stranding this change exists to prevent, on a happy path.
func (c *Client) terminalEgressPhaseDeadline() time.Time {
	budget := c.TerminalEgressBudget
	if budget <= 0 {
		budget = DefaultTerminalEgressBudget
	}
	deadline := time.Now().Add(budget)
	if !c.terminalEgressDeadline.CompareAndSwap(0, deadline.UnixNano()) {
		// Another terminal call armed it first; join that phase.
		return time.Unix(0, c.terminalEgressDeadline.Load())
	}
	return deadline
}

// settlingEgressContext is the phase context for the SETTLING uploads
// (ShipTrace, ShipPlan, ShipAcceptance): the shared phase deadline MINUS the
// reserve withheld for the last-word report. The caller MUST defer the
// returned cancel.
//
// The reserve is a SPLIT of the phase, not an addition to it, so the combined
// bound stays the budget. A reserve at or above the whole budget would leave a
// settling upload no time at all, so it is clamped to half the budget.
func (c *Client) settlingEgressContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := c.terminalEgressPhaseDeadline()
	budget := c.TerminalEgressBudget
	if budget <= 0 {
		budget = DefaultTerminalEgressBudget
	}
	reserve := c.TerminalEgressReserve
	if reserve <= 0 {
		reserve = DefaultTerminalEgressReserve
	}
	if reserve > budget/2 {
		reserve = budget / 2
	}
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

// lastWordEgressContext is the phase context for ReportRunnerFailure: the FULL
// shared phase deadline, so the reserve the settling uploads did not touch is
// what this call gets to spend. The caller MUST defer the returned cancel.
func (c *Client) lastWordEgressContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, c.terminalEgressPhaseDeadline())
}

// endTerminalEgressPhase CLOSES the shared terminal-egress phase so the next
// terminal call opens a fresh one. Called by ShipTrace, ShipPlan,
// ShipAcceptance and ReportRunnerFailure on their SUCCESS paths only.
//
// Success is the signal because it is the one outcome that PROVES the backend
// is reachable: the phase exists to bound the blocking cost of ONE outage, and
// an upload that landed means there is no outage left to bound. A FAILING
// terminal call deliberately leaves the phase armed — that is what makes the
// ReportRunnerFailure fallback a ShipTrace failure triggers share the bound
// instead of stacking a second budget on it.
//
// Residual, stated rather than papered over: a terminal call that fails and is
// NOT followed by a fallback in the same phase leaves the phase armed, so a
// much later terminal call on the same Client could still be born expired. The
// runner's own sequencing makes that unreachable — a failed settling upload is
// always followed by the last-word report and then process exit — and closing
// it by re-arming on expiry would forfeit the combined bound the approval
// condition asks for.
func (c *Client) endTerminalEgressPhase() {
	c.terminalEgressDeadline.Store(0)
}

// IssuedKey is what IssueKey returns: the freshly minted keypair
// plus the issuance window. The runner must store PrivateKey in
// process memory only and never persist it.
type IssuedKey struct {
	RunID      string
	PublicKey  ed25519.PublicKey
	PrivateKey ed25519.PrivateKey
	IssuedAt   time.Time
	ExpiresAt  time.Time
}

// signingKeyResponse mirrors the backend's response shape exactly.
// Field names match docs/api/v0.openapi.yaml.
type signingKeyResponse struct {
	RunID      string    `json:"run_id"`
	PublicKey  string    `json:"public_key"`  // base64
	PrivateKey string    `json:"private_key"` // base64
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// IssueKey calls POST /v0/runs/{run_id}/signing-key and returns the
// decoded key material.
//
// Multi-call against backends with migration 0012+: each call inserts
// a new row, every stage's fresh runner process gets its own private
// key, and the backend's Verify accepts a signature from ANY unexpired
// key for the run (#1872), so a sibling stage's rotation does not
// invalidate an in-flight runner's still-open upload. Older
// backends return 409 ErrAlreadyIssued for the second call; we keep
// that mapping as a defensive shim (callers shouldn't see it in
// practice). Single-attempt either way — IssueKey doesn't retry on
// transient errors so the caller can decide whether to abort or
// surface them.
func (c *Client) IssueKey(ctx context.Context, runID string, ttl time.Duration) (*IssuedKey, error) {
	body := struct {
		TTLSeconds int `json:"ttl_seconds,omitempty"`
	}{}
	if ttl > 0 {
		body.TTLSeconds = int(ttl.Seconds())
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("upload: marshal request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/signing-key", c.BaseURL, url.PathEscape(runID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("upload: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upload: issue key: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated:
		// fall through
	case http.StatusConflict:
		return nil, ErrAlreadyIssued
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		brief, full := readClassifiableBody(resp)
		code, _ := errorEnvelopeCode(full)
		switch {
		case resp.StatusCode == http.StatusForbidden && code == "signing_key_local_only":
			return nil, ErrSigningKeyLocalOnly
		case resp.StatusCode == http.StatusUnauthorized && code == "oidc_missing":
			return nil, ErrSigningKeyOIDCRequired
		}
		return nil, statusErrorFromBody("issue key", resp, brief)
	}

	var out signingKeyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("upload: decode response: %w", err)
	}

	pub, err := base64.StdEncoding.DecodeString(out.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("upload: decode public key: %w", err)
	}
	priv, err := base64.StdEncoding.DecodeString(out.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("upload: decode private key: %w", err)
	}
	return &IssuedKey{
		RunID:      out.RunID,
		PublicKey:  ed25519.PublicKey(pub),
		PrivateKey: ed25519.PrivateKey(priv),
		IssuedAt:   out.IssuedAt,
		ExpiresAt:  out.ExpiresAt,
	}, nil
}

// ShipArgs collects everything ShipTrace needs.
type ShipArgs struct {
	RunID      string
	StageID    string
	Variant    string // "raw" or "redacted"
	Bundle     []byte
	PrivateKey ed25519.PrivateKey
	// StageExecution is the attempt the trace belongs to, from the prompt
	// response. 0 sends no StageExecutionHeader.
	StageExecution int
	// Bundle stays the baseline. ChildBundle is the optional complete redacted variant.
	ChildBundle []byte
	ChildPR     *ChildPRDelivery
}

// ShipResult is the (run, stage, variant, content_hash) tuple the
// backend echoes on 202.
//
// StageState and StageFailureKind (#5535) report what the upload did to the
// stage: StageState is the stage's state after the upload (`running` means
// held for the runner's /pull-request report), and StageFailureKind, set
// only on a failed stage, is the closed value `trace_rejected` (the backend
// refused the stage at trace time) or `implement_review_rejected` (the #877
// gating implement-review reject; the runner still pushes and the backend
// closes the PR). Both are empty from an older backend, or when the backend
// could not read the stage, and an empty value keeps the runner's existing
// behaviour, except that a fix-up is then not pushed.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
// backend/internal/server.traceUploadResponse. Pinned by the shared golden
// testdata/wire/trace_upload_response.json, which the backend marshals and
// upload_test decodes, and by the wirecontract trace_upload_response pair.
type ShipResult struct {
	RunID            string `json:"run_id"`
	StageID          string `json:"stage_id"`
	Variant          string `json:"variant"`
	ContentHash      string `json:"content_hash"`
	StageState       string `json:"stage_state,omitempty"`
	StageFailureKind string `json:"stage_failure_kind,omitempty"`
}

// ShipTrace signs the bundle's content hash and POSTs it to
// /v0/runs/{run_id}/trace. Retries transient failures (5xx, network
// errors); a 401 signature_invalid is permanent and bubbles up as
// ErrSignatureRejected.
func (c *Client) ShipTrace(ctx context.Context, args ShipArgs) (*ShipResult, error) {
	// Pin the input for all retries and the eventual receipt. Never associate
	// an in-flight delivery with a later pass's body or attempt.
	var child *ChildPRDelivery
	if args.ChildPR != nil && args.Variant == "redacted" {
		args.ChildPR.Receipt = nil
		args.ChildPR.CandidateSent = false
		pinned := *args.ChildPR
		child = &pinned
	}

	if len(args.Bundle) == 0 {
		return nil, errors.New("upload: empty bundle")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/trace?stage_id=%s&variant=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
		url.QueryEscape(args.Variant),
	)

	// TERMINAL EGRESS (E68.7 / #2897): this is the POST that SETTLES the
	// stage. A lost one leaves the stage `running` forever — recoverable only
	// via POST /v0/runs/{id}/stages/{id}/reap-failure — so it rides the capped
	// terminal budget rather than the blip budget a progress tick uses.
	//
	// The deadline is SHARED with the ReportRunnerFailure fallback this call's
	// failure triggers (approval condition 1 on #2897): one outage gets ONE
	// ~90s phase bound, not two stacked 75s retry budgets.
	maxRetries, backoff, backoffCap := c.terminalRetryPolicy()
	ctx, cancel := c.settlingEgressContext(ctx)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}

		selected := args.Bundle
		enriched := len(args.ChildBundle) != 0 && c.childSupported(ctx, args.RunID, args.StageID, child)
		if enriched {
			selected = args.ChildBundle
		}
		digest := sha256.Sum256(selected)
		sigHex := hex.EncodeToString(ed25519.Sign(args.PrivateKey, digest[:]))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(selected))
		if err != nil {
			return nil, fmt.Errorf("upload: build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/gzip")
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		if args.StageExecution > 0 {
			req.Header.Set(StageExecutionHeader, strconv.Itoa(args.StageExecution))
		}
		req.Header.Set("Accept", "application/json")
		// Set Content-Length explicitly so server-side limits engage
		// before we stream a giant body. The server caps at 64 MiB.
		req.ContentLength = int64(len(selected))

		resp, err := c.deliver(req, enriched)
		if err != nil {
			lastErr = fmt.Errorf("upload: ship trace: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusAccepted:
			var out ShipResult
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("upload: decode response: %w", err)
			}
			if child != nil {
				args.ChildPR.CandidateSent = enriched
			}
			if enriched {
				args.ChildPR.Receipt = verifiedChildPRReceipt(&out, args.RunID, args.StageID, child.StageAttempt, child.Body, digest)
			}
			// The trace landed: the outage this phase bounds is over, so
			// close it rather than leaving a later terminal call to inherit
			// a spent deadline (see endTerminalEgressPhase).
			c.endTerminalEgressPhase()
			return &out, nil
		case resp.StatusCode == http.StatusUnauthorized:
			// Signature problems don't get better with retries.
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusConflict:
			err := conflictError("ship trace", resp)
			_ = resp.Body.Close()
			return nil, err
		case resp.StatusCode >= 500:
			lastErr = statusError("ship trace", resp)
			_ = resp.Body.Close()
			continue
		default:
			lastErr = statusError("ship trace", resp)
			_ = resp.Body.Close()
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("upload: ship trace exhausted retries: %w", lastErr)
}

// FetchPromptArgs collects everything FetchPrompt needs.
type FetchPromptArgs struct {
	StageID    string
	PrivateKey ed25519.PrivateKey
	// StageExecution is the StageExecutionHeader value: the number of the attempt
	// the host started this runner for, StageExecutionManual or
	// StageExecutionUnknown. Empty sends no header.
	StageExecution string
}

// AcceptanceProvision is the runner twin of the backend's
// acceptance_provision block (ADR-160 D3 / D7, #5989): the spec-declared
// provisioner argv, the optional teardown argv, the optional budgets (absent =
// the runner's own defaults) and the run record's repository.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceProvision (backend/internal/server/prompt.go), pinned by
// the ModeExact wirecontract pair acceptance_provision and the shared golden
// testdata/wire/acceptance_provision_prompt.json.
type AcceptanceProvision struct {
	Argv             []string `json:"argv"`
	TeardownArgv     []string `json:"teardown_argv,omitempty"`
	TimeoutSecs      *int     `json:"timeout_secs,omitempty"`
	ReadyTimeoutSecs *int     `json:"ready_timeout_secs,omitempty"`
	Repo             string   `json:"repo"`
}

// FetchedPrompt is the (stage_id, stage_type, prompt, prompt_hash,
// agent_timeout_seconds) tuple the backend returns. Mirrors docs/api/v0.openapi.yaml.
// AgentTimeoutSeconds is the spec-resolved wall-clock cap for the agent
// invocation; 0 means the backend could not resolve a spec-governed timeout
// and the runner should fall back to its own constant.
type FetchedPrompt struct {
	StageID             string `json:"stage_id"`
	StageType           string `json:"stage_type"`
	Prompt              string `json:"prompt"`
	PromptHash          string `json:"prompt_hash"`
	AgentTimeoutSeconds int    `json:"agent_timeout_seconds"`
	DecomposedFromRunID string `json:"decomposed_from_run_id,omitempty"`
	// SliceIndex is the decomposed child's 0-based sub_plan position
	// (E24.1 / #1141 / ADR-041), echoed by the backend only for
	// decomposed children. The runner routes the child onto its own
	// sole-writer slice branch fishhawk/run-<parent>/slice-<n>.
	// omitempty drops a 0 value: the runner reads it only when
	// DecomposedFromRunID is set, defaulting to 0 — the correct value
	// for slice 0.
	SliceIndex           int    `json:"slice_index,omitempty"`
	VerifyCommand        string `json:"verify_command,omitempty"`
	VerifyTimeoutSeconds int    `json:"verify_timeout_seconds,omitempty"`
	// VerifyMaxIterations is the verify-fix loop budget from
	// executor.verify.max_iterations. 0 (or absent) preserves the
	// single-shot demote-on-failure gate; >0 enables the bounded fix
	// loop. Decoded and threaded through but not yet consumed.
	VerifyMaxIterations int `json:"verify_max_iterations,omitempty"`
	// VerifyScopedPrepass is the stage's executor.verify.scoped_prepass
	// (E118.30 / #6000, ADR-161 D6): auto | always | never as the spec
	// declares it, "" when the spec is silent or the backend predates the
	// field. Decoded verbatim; the runner validates it and owns the
	// precedence over the deprecated FISHHAWK_GATE_SCOPED_PREPASS host
	// fallback. No --verify-* flag overrides it.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// the backend's promptResponse.VerifyScopedPrepass
	// (backend/internal/server/prompt.go), pinned by the wirecontract
	// prompt_response pair and the shared golden
	// testdata/wire/verify_scoped_prepass_prompt.json.
	VerifyScopedPrepass string `json:"verify_scoped_prepass,omitempty"`
	// DiffCoverage is the stage's spec-declared `diff_coverage` constraint
	// (workflow-v1.6, ADR-059 / #1888), echoed by the backend so the runner
	// knows what coverage command to run, where it writes its report, and
	// what threshold the backend will hold the measurement to. Nil (the
	// byte-identical default) when the stage does not declare it — the
	// runner then runs no coverage command and emits no evidence, and the
	// backend's gate never fires.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the backend's promptResponse.DiffCoverage / diffCoverageConfig
	// (backend/internal/server/prompt.go). Same independent-struct-by-tag
	// convention as ScopeExemptions / BindingAssertions / AgentVersionRange.
	// A tag drift silently DISABLES the measurement — the runner decodes
	// nil, runs nothing, and the gate reports nothing wrong because it never
	// ran. That is the silent-no-op failure the constraint exists to
	// eliminate, so the decode side is pinned by a test feeding the
	// BACKEND's literal json field names.
	DiffCoverage *DiffCoverageConfig `json:"diff_coverage,omitempty"`
	// GateContainer is the stage's effective workflow-v2 `gate_container`
	// declaration (E51.3 / #2136) as the backend resolved it by stage
	// identity: the stage's own block (source "stage") or the workflow's
	// (source "workflow"). Nil when neither declares one — the runner then
	// applies FISHHAWK_GATE_IMAGE and its fallback exactly as before. The
	// runner, not the backend, applies the image policy, pull and build.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the backend's promptResponse.GateContainer / gateContainerConfig
	// (backend/internal/server/prompt.go) — the gate_container_config
	// ModeExact pair in backend/internal/wirecontract, plus the shared golden
	// testdata/wire/gate_container_prompt.json both modules' tests read. A
	// drift decodes nil and silently runs the operator's image instead of
	// the declared one.
	GateContainer *GateContainerConfig `json:"gate_container,omitempty"`
	// SliceGate is the decomposition-child slice-gate config (#5498): the
	// repository's declared forced-full paths and inert paths, or the reason
	// the slice gate is unavailable. The backend serves it ONLY on a
	// non-fix-up implement stage of a decomposition child that is not a
	// merge-candidate verify pass; nil means not offered, and the runner then
	// keeps today's full gate (slice_gate_not_offered).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// the backend's promptResponse.SliceGate
	// (backend/internal/server/prompt.go) — the slice_gate_config ModeExact
	// pair in backend/internal/wirecontract, plus the shared golden
	// testdata/wire/slice_gate_prompt.json. A drift decodes nil, which fails
	// safe to the full gate.
	SliceGate *SliceGateConfig `json:"slice_gate,omitempty"`
	// MinRunnerVersion is the minimum runner version the backend requires.
	// Non-empty only when the backend is a release build. The runner compares
	// this against its own version and exits with exitVersionSkew when it is
	// older than required.
	MinRunnerVersion string `json:"min_runner_version,omitempty"`
	// AgentVersionRange is the stage executor's spec-declared agent CLI
	// compatibility range (executor.agent_version, E32.13 / #1743): a semver
	// comparator range (e.g. ">=2.1 <2.2") the workflow was validated
	// against. Non-empty only when the stage's executor declares it. Before
	// spawning the coding agent the runner compares its resolved (#1769-probed)
	// CLI version against this range and fails the stage LOUDLY pre-spawn
	// (category C, agent_version_mismatch) on an out-of-range version, or
	// degrades to a warn and proceeds when the version is unprobeable/unknown.
	// Empty (the byte-identical default) means no constraint — no check runs,
	// mirroring the MinRunnerVersion precedent.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (min/agent_version_range) MUST
	// stay byte-identical to the backend's promptResponse.AgentVersionRange
	// (backend/internal/server/prompt.go). Same independent-struct-by-tag
	// convention as MinRunnerVersion / ImplementModel. A tag drift silently
	// disables the pre-spawn compatibility check.
	AgentVersionRange string `json:"agent_version_range,omitempty"`
	// AgentSelfRetry is true when the workflow spec opts the stage into
	// ADR-023 runner-side self-retry on category-A/C failures.
	AgentSelfRetry bool `json:"agent_self_retry,omitempty"`
	// MaxRetriesSnapshot and RetryAttempt let the runner compute the
	// remaining self-retry budget without an additional API call.
	MaxRetriesSnapshot int `json:"max_retries_snapshot,omitempty"`
	RetryAttempt       int `json:"retry_attempt,omitempty"`
	// StageAttempt is the stage's per-attempt identity token (#3598), the
	// backend's run.StageAttemptToken of dispatched_at. The runner echoes it
	// back as expected_attempt on its terminal-failure self-report
	// (ReportRunnerFailure) so a superseded attempt can never reap a live one.
	// Empty on a backend that predates the field: the runner then has no
	// anchor and skips the self-report.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (`stage_attempt`) MUST stay
	// byte-identical to the backend's promptResponse.StageAttempt
	// (backend/internal/server/prompt.go).
	StageAttempt string `json:"stage_attempt,omitempty"`
	// StageExecution is the number of the attempt this prompt belongs to. The
	// runner sends it back with the plan upload. 0 on a backend that predates the
	// field. The json tag MUST stay byte-identical to the backend's
	// promptResponse.StageExecution.
	StageExecution int `json:"stage_execution"`
	// ScopeFiles is the approved plan's scope.files, echoed by the
	// backend on implement stages so the runner can bound the commit
	// to exactly those declared paths instead of `git add -A` (#581).
	// Empty when no approved plan was available — the runner falls
	// back to staging every change.
	ScopeFiles []ScopeFile `json:"scope_files,omitempty"`
	// BindingAssertions is the operator-declared binding-assertion list
	// (#1171), echoed by the backend on implement stages only when an
	// approved plan declared them. Each entry is a deterministic,
	// post-implement substring check the runner evaluates against the
	// committed scope-only tree before the push; an unsatisfied assertion
	// fails the stage category-B. Empty (the byte-identical default) when
	// no assertions were declared — the gate is a no-op. The json tags
	// (type/path/literal) are byte-identical to the backend's
	// bindingAssertion prompt-response struct so the declaration
	// round-trips approve-request → audit payload → prompt-response →
	// this decoder unchanged.
	BindingAssertions []BindingAssertion `json:"binding_assertions,omitempty"`
	// Counterfactuals is the approved plan's runner-executed counterfactual
	// list (E85.3 / #4143), one CounterfactualSpec per plan entry in plan
	// order, served by the backend on an implement stage only when the run's
	// approved plan declares entries, the run is not a decomposition child and
	// the dispatch is not a merge-candidate verify-only pass. The runner
	// executes each entry after the committed-tree verify gate passes and
	// records one counterfactual_observed event per entry. Empty (the
	// byte-identical default) everywhere else.
	//
	// CROSS-MODULE WIRE CONTRACT: the element tags are byte-identical to the
	// backend's counterfactualSpec (backend/internal/server/prompt.go) — the
	// counterfactual_spec ModeExact pair in backend/internal/wirecontract,
	// plus the shared golden testdata/wire/counterfactual_spec.json.
	Counterfactuals []CounterfactualSpec `json:"counterfactuals,omitempty"`
	// ScopeExemptions is the operator-declared exempt_scope_files list
	// (#1229), echoed by the backend on implement stages only when the run's
	// recovery (resume_run exempt_scope_files) recorded operator-justified
	// exemptions on its plan_reused_from provenance. Each entry marks a
	// declared scope.files path the operator justified as unchanged, so the
	// runner SUBTRACTS it from the #1151 scope-completeness shortfall exactly
	// like a #1153 agent self-exemption — it does NOT widen scope (no
	// scope-amendment row). Empty (the byte-identical default) on every
	// non-recovery run — the gate is the strict #1151 default. The json tags
	// (scope_exemptions/path/reason) are byte-identical to the backend's
	// promptResponse.ScopeExemptions / scopeExemption prompt-response struct,
	// the runner↔backend wire contract for the exemption round-trip (the same
	// cross-module convention as BindingAssertions/#1171 and add_scope_files/
	// #824). CRITICAL: these arrive in the prompt, not the consumable #1153
	// sidecar, so the runner holds them in a separate var that survives the
	// base-rebase re-invoke reset.
	ScopeExemptions []ScopeExemption `json:"scope_exemptions,omitempty"`
	// CommitAuthorName / CommitAuthorEmail are the GitHub App bot
	// account's git commit identity, resolved backend-side from the App
	// (slug + bot user-id) so App-backed commits attribute to the App's
	// bot account (#722). Empty when the backend couldn't resolve it (no
	// App JWT, dev/CLI) — the runner falls back to
	// gitops.DefaultAuthorName/DefaultAuthorEmail.
	CommitAuthorName  string `json:"commit_author_name,omitempty"`
	CommitAuthorEmail string `json:"commit_author_email,omitempty"`
	// ImplementModel is the backend-resolved implement model id (#1013),
	// echoed by the backend on an implement-stage prompt so the runner pins
	// the agent spawn to it (the claudecode adapter appends `--model
	// <ImplementModel>` when set). The backend resolves it through the
	// implement-model ladder: operator gate decision > plan
	// model_recommendation.implement_model > spec executor.model > deployment
	// default. EMPTY/omitted (the common case on every run today) means no
	// rung supplied a model, and the runner leaves agent.Invocation.Model
	// unset so the adapter spawns on its built-in default — byte-identical to
	// today's spawn.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (implement_model) MUST stay
	// byte-identical to the backend's promptResponse.ImplementModel
	// (backend/internal/server/prompt.go) so the wire value round-trips. Same
	// independent-struct-by-tag convention as ScopeExemptions (#1229) and
	// BindingAssertions (#1171). A tag drift silently drops the model and the
	// runner falls back to today's spawn.
	ImplementModel string `json:"implement_model,omitempty"`
	// PlanModel is the backend-resolved plan model id (#1416), echoed by the
	// backend on a plan-stage prompt so the runner pins the plan agent spawn to
	// it (the claudecode adapter appends `--model <PlanModel>` when set), reusing
	// the same FetchedPrompt -> agent.Invocation.Model seam as ImplementModel.
	// The backend resolves it through the plan-model ladder: spec executor.model
	// (plan stage) > deployment default, with the operator gate rung added by a
	// sibling slice. EMPTY/omitted (the common case on every run today) means no
	// rung supplied a model, and the runner leaves agent.Invocation.Model unset so
	// the adapter spawns on its built-in default — byte-identical to today's spawn.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (plan_model) MUST stay
	// byte-identical to the backend's promptResponse.PlanModel
	// (backend/internal/server/prompt.go) so the wire value round-trips. Same
	// independent-struct-by-tag convention as ImplementModel. A tag drift silently
	// drops the model and the runner falls back to today's spawn.
	PlanModel string `json:"plan_model,omitempty"`
	// ReasoningEffort is the dispatched stage executor's backend-resolved
	// reasoning effort (#3896), echoed on ANY agent-stage prompt (plan,
	// implement incl. fix-up, acceptance) whose spec declares
	// executor.reasoning_effort. The runner pins it onto
	// agent.Invocation.ReasoningEffort (claudecode `--effort <e>`, codex
	// `-c model_reasoning_effort=<e>`). ReasoningEffortSource names the
	// winning ladder rung (`spec` today) and is informational. EMPTY/omitted
	// leaves the spawn byte-identical to today.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (reasoning_effort,
	// reasoning_effort_source) MUST stay byte-identical to the backend's
	// promptResponse.ReasoningEffort / ReasoningEffortSource
	// (backend/internal/server/prompt.go); the shared golden
	// testdata/wire/reasoning_effort_prompt.json pins both sides. A tag drift
	// silently drops the effort and the runner spawns at today's default.
	ReasoningEffort       string `json:"reasoning_effort,omitempty"`
	ReasoningEffortSource string `json:"reasoning_effort_source,omitempty"`
	// Fixup is true when this implement stage is an operator-triggered
	// implement-review fix-up pass (sub-plan A / #762). A fix-up re-runs
	// the implement agent against the selected concerns and commits the
	// result onto the EXISTING PR branch (FixupBranch) via the runner's
	// RebaseFromRemote path, UPDATING the open PR rather than opening a
	// new one — distinct from a fresh implement stage. Both false/empty
	// on a normal implement stage; the runner's branch routing falls
	// through to the per-stage branch unchanged.
	Fixup bool `json:"fixup,omitempty"`
	// FixupBranch is the existing PR branch a fix-up pass commits onto.
	// Non-empty only when Fixup is true. The runner checks out + rebases
	// this branch (fetch + pull --rebase) and pushes the fix-up commit so
	// the open PR's head advances; it does NOT call OpenPR.
	FixupBranch string `json:"fixup_branch,omitempty"`
	// FixupExpectedHeadSHA is the run's recorded head — the newest
	// reported head_sha in the backend's lineage ledger. Non-empty only
	// when Fixup is true. Before invoking the agent on a fix-up pass the
	// runner fetches + checks out FixupBranch and verifies the fetched tip
	// equals this SHA (ADR-035, #967), failing fast on a mismatch. Empty
	// (older backend, or backend-side resolution failure) means the runner
	// skips the comparison and proceeds with checkout only.
	FixupExpectedHeadSHA string `json:"fixup_expected_head_sha,omitempty"`
	// FixupPolicyIncrement is true ONLY on a decomposed PARENT's fix-up
	// (#4391), the parent analogue of #765's per-child increment base: the
	// runner measures both git_diff emitters against the consolidated tip it
	// fetched for the pass (cfg.fixupIncrementBaseSHA) instead of the base
	// branch, so max_files_changed — in-band and in the backend's policy
	// re-evaluation — bounds the fix-up's own increment rather than the whole
	// fan-out. False/absent everywhere else (and from an older backend), which
	// keeps today's cumulative diff.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (fixup_policy_increment) MUST
	// stay byte-identical to the backend's promptResponse.FixupPolicyIncrement
	// (backend/internal/server/prompt.go).
	FixupPolicyIncrement bool `json:"fixup_policy_increment,omitempty"`
	// PlanRevision is true ONLY on a PLAN stage dispatch of a run that holds a
	// durable plan_revised constraint (#4867). The runner then fast-forwards
	// the reused lineage worktree to the current declared base before it
	// captures the plan seed (planRevisionBaseAdvanceEligible), so a revised
	// planner reads the base as it stands now. Once a revise recorded a
	// constraint, every later plan dispatch of the run carries it too.
	// False/absent on a first-pass plan, on every non-plan stage and from an
	// older backend, which keeps today's no-advance plan dispatch.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (plan_revision) MUST stay
	// byte-identical to the backend's promptResponse.PlanRevision
	// (backend/internal/server/prompt.go).
	PlanRevision bool `json:"plan_revision,omitempty"`
	// FixupApplyPatches is the near-deterministic apply-list (#1165): one
	// reviewer-emitted unified diff per routed concern, in routing order.
	// Non-empty ONLY on a fix-up dispatch whose routed concerns EVERY carry a
	// suggested_patch (the backend's all-or-nothing eligibility gate). The
	// runner then attempts `git apply --3way` of each patch against the
	// already-checked-out PR branch and, on a clean apply that passes the
	// committed-tree verify gate, commits/pushes via the existing fixup_pushed
	// path WITHOUT spawning the agent. ANY apply or verify failure, or an empty
	// list (a routed concern lacked a patch), sends the runner down the
	// unchanged agent fix-up path. Empty on a normal implement dispatch and on
	// a non-eligible fix-up — byte-identical to today. The wire tag
	// (fixup_apply_patches / patch) matches the backend's fixupApplyPatch shape.
	FixupApplyPatches []FixupApplyPatch `json:"fixup_apply_patches,omitempty"`

	// ConflictResolution is true when this implement stage is an
	// operator-authorized, bounded conflict-resolution pass (#3202): the
	// operator invoked fishhawk_rebase_run_branch, the base merge conflicted,
	// and the backend re-opened this stage to have the agent resolve the
	// conflict ON the run branch instead of failing closed. The runner performs
	// the base merge LOCALLY, gates the agent's edits to the conflicted hunks,
	// and pushes the single merge commit itself — it does NOT take any of the
	// ordinary implement / fix-up branch, worktree or verify wiring.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (conflict_resolution /
	// conflict_resolution_branch / conflict_resolution_base_ref /
	// conflict_resolution_expected_head_sha) MUST stay byte-identical to the
	// backend's promptResponse (backend/internal/server/prompt.go). Same
	// independent-struct-by-tag convention as the Fixup* family above; a tag
	// drift silently DISABLES the pass — the runner decodes false, takes the
	// ordinary implement path against a repository the operator expected to be
	// mid-merge, and nothing reports that the pass never ran.
	ConflictResolution bool `json:"conflict_resolution,omitempty"`
	// ConflictResolutionBranch is the run branch the pass runs ON. Non-empty
	// only when ConflictResolution is true.
	ConflictResolutionBranch string `json:"conflict_resolution_branch,omitempty"`
	// ConflictResolutionBaseRef is the base branch whose advance conflicts. The
	// runner qualifies it against its remote before merging.
	ConflictResolutionBaseRef string `json:"conflict_resolution_base_ref,omitempty"`
	// ConflictResolutionExpectedHeadSHA is the run-branch tip the backend
	// anchored the trigger to. The runner refuses BEFORE mutating anything when
	// the checked-out tip differs.
	ConflictResolutionExpectedHeadSHA string `json:"conflict_resolution_expected_head_sha,omitempty"`
	// ConflictResolutionSummary is the backend's capability advert (#4795): true
	// only on a conflict-resolution prompt served by a fishhawkd that validates
	// and stores the resolution summary (resolved_paths / resolution_*). The
	// runner computes and ships the summary ONLY when this is true, so a newer
	// runner talking to an older backend sends today's body unchanged.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's promptResponse.ConflictResolutionSummary
	// (backend/internal/server/prompt.go); the prompt_response pair in
	// backend/internal/wirecontract pins it.
	ConflictResolutionSummary bool `json:"conflict_resolution_summary,omitempty"`

	// MergeCandidateVerify is true when this implement stage is a VERIFY-ONLY
	// merge-candidate pass (ADR-090 D3 / #4018): a Fishhawk write (base
	// advance, conflict-resolution push or fan-in integration) produced a head
	// no runner gated. The runner fetches the run-branch tip, refuses unless it
	// equals MergeCandidateVerifyExpectedHeadSHA, runs ONLY the declared verify
	// command in full form in the isolated committed-tree gate, and ships one
	// OutcomeMergeCandidateVerified report — no agent, no commit, no push.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags (merge_candidate_verify /
	// merge_candidate_verify_branch / merge_candidate_verify_expected_head_sha /
	// merge_candidate_verify_cause) MUST stay byte-identical to the backend's
	// promptResponse (backend/internal/server/prompt.go). A tag drift silently
	// DISABLES the pass: the runner decodes false and takes the ordinary
	// implement path.
	MergeCandidateVerify bool `json:"merge_candidate_verify,omitempty"`
	// MergeCandidateVerifyBranch is the run branch whose tip is verified.
	MergeCandidateVerifyBranch string `json:"merge_candidate_verify_branch,omitempty"`
	// MergeCandidateVerifyExpectedHeadSHA is the head the result binds to.
	MergeCandidateVerifyExpectedHeadSHA string `json:"merge_candidate_verify_expected_head_sha,omitempty"`
	// MergeCandidateVerifyCause names the write that produced the head:
	// base_advance, conflict_resolution, fan_in or train_candidate.
	MergeCandidateVerifyCause string `json:"merge_candidate_verify_cause,omitempty"`
	// MergeCandidateVerifyCandidateID and MergeCandidateVerifyDiffBaseSHA are
	// the train anchors of a speculative merge-train candidate pass (ADR-150
	// D3, #5647): the candidate identity and the diff base C(k-1) the gate
	// measures against (FISHHAWK_DIFF_BASE). Served ONLY on a train_candidate
	// pass, and only to a runner advertising CapabilityMergeCandidateTrainVerify;
	// a depth-1 pass omits both. The runner runs a train pass only when BOTH
	// are present (train_request_incomplete otherwise).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// backend's promptResponse (backend/internal/server/prompt.go).
	MergeCandidateVerifyCandidateID string `json:"merge_candidate_verify_candidate_id,omitempty"`
	MergeCandidateVerifyDiffBaseSHA string `json:"merge_candidate_verify_diff_base_sha,omitempty"`
	// OpenPRFromHeldCommit is true on an operator EXEMPT resolution of a
	// scope-completeness park (#1231): the implement stage previously parked
	// because the missing-declared-scope-file gate was its sole failure, and the
	// runner pushed the gate-verified commit to the run branch WITHOUT opening a
	// PR. The operator decided exempt, so the backend dispatches THIS stage to
	// open the PR from that exact held commit with NO agent re-invocation
	// (zero-re-run). The runner skips the agent, the gates, and CommitAndPush
	// entirely (the commit already exists on the branch) and opens the PR from
	// HeldCommitBranch at HeldCommitSHA. Both false/empty on every other
	// dispatch. The wire tags (open_pr_from_held_commit / held_commit_sha /
	// held_commit_branch) are byte-identical to the backend's prompt-response
	// scope-completeness exempt fields, the runner↔backend wire contract for the
	// exempt resolution (the same cross-module convention as ScopeExemption /
	// #1229 and BindingAssertions / #1171).
	OpenPRFromHeldCommit bool `json:"open_pr_from_held_commit,omitempty"`
	// HeldCommitSHA is the head commit the scope-completeness park pushed to the
	// run branch (#1231). Non-empty only when OpenPRFromHeldCommit is true. The
	// runner asserts the branch tip equals this SHA before opening the PR so the
	// opened PR head is byte-identical to the gate-verified held tree (ADR-035).
	HeldCommitSHA string `json:"held_commit_sha,omitempty"`
	// HeldCommitBranch is the run branch the held commit was pushed to (#1231).
	// Non-empty only when OpenPRFromHeldCommit is true. The runner opens the PR
	// with this branch as head.
	HeldCommitBranch string `json:"held_commit_branch,omitempty"`
	// HeldCommitBaseSHA is the base commit the held commit was built on (#2563).
	// Non-empty only when OpenPRFromHeldCommit is true. The runner ships it as
	// the pull-request artifact's base_sha, which the backend's success-arm
	// validate() REQUIRES — without it the exempt resume opens the PR and then
	// always fails category-B, orphaning the PR (#2562). When this is empty on an
	// exempt dispatch the runner refuses the resume BEFORE calling the forge
	// (category-C, no orphaned PR) rather than opening one it cannot ship. The
	// wire tag (held_commit_base_sha) is byte-identical to the backend's
	// prompt-response promptResponse.HeldCommitBaseSHA — the same cross-module
	// convention as the three exempt fields above.
	HeldCommitBaseSHA string `json:"held_commit_base_sha,omitempty"`
	// HeldCommitResumeKind DISCRIMINATES which recovery the held-commit trio
	// above encodes (#2169). Empty is the legacy #1231 scope-completeness EXEMPT
	// resolution, byte-identical to every dispatch before this field existed.
	// "pr_open" is the PR-open CHECKPOINT resume: the implement stage already
	// committed and PUSHED (CommitAndPush succeeded) and then failed opening the
	// PR or shipping the artifact — typically a sustained forge outage — so the
	// backend re-dispatches the stage to re-attempt ONLY the idempotent
	// adopt-then-create OpenPR (#2167) from the pushed head, with no agent
	// re-invocation. The two kinds differ in the runner's behavior: a "pr_open"
	// resume additionally verifies the run branch's REMOTE TIP still equals
	// HeldCommitSHA before touching the forge (the held commit was never
	// operator-reviewed at a park gate, so a branch moved by
	// fishhawk_reset_run_branch must not produce an artifact whose head_sha
	// lies), and re-reports the checkpoint on its own failure so a multi-retry
	// outage never degrades back to a full agent re-run.
	//
	// "push" (E45.86 / #3621) is the push-failure resume: the gate-verified
	// commit exists LOCALLY only, so the runner re-proves its tree against
	// HeldCommitVerifiedTreeSHA and publishes it before opening the PR.
	// "reverify" (#4190) is the verify-failure resume, served ONLY to a runner
	// advertising CapabilityReverifyResume and never to a decomposition child or
	// a fix-up: HeldCommitSHA is the pinned head of the last verify_run a
	// committed-tree gate failed category C, HeldCommitBaseSHA its parent, and
	// NO verified tree is served (nothing certified it). The runner re-runs the
	// reproducible pre-push gates and one full-form verify over it before it
	// publishes anything, and falls back to the ordinary agent pass when the
	// held commit cannot be resumed.
	//
	// The wire tag (held_commit_resume_kind) is byte-identical to the backend's
	// promptResponse.HeldCommitResumeKind — the same cross-module
	// independent-struct-by-tag convention as the four fields above. omitempty,
	// so a legacy exempt dispatch and every non-resume dispatch stay
	// byte-identical to today.
	HeldCommitResumeKind string `json:"held_commit_resume_kind,omitempty"`
	// HeldCommitPRTitle and HeldCommitPRBody are the pull-request text the
	// held-commit resume opens its PR with (#2570) — the agent-authored title +
	// body recovered from the park row / checkpoint payload, or the backend's
	// documented issue-context fallback when no agent text survived. Served ONLY
	// alongside the held-commit trio above; empty on every other dispatch.
	//
	// PER-FIELD, NOT ALL-OR-NOTHING (#2570 binding condition 4): each is used
	// independently, so a recovered title is never discarded because the body was
	// empty. The runner falls back to its own placeholder only for whichever
	// field is empty.
	//
	// HeldCommitPRBody EXCLUDES the Fishhawk attribution footer: the opening
	// runner owns that footer and appends it exactly once (see HeldCommitPRText).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// backend's promptResponse.HeldCommitPRTitle / HeldCommitPRBody
	// (backend/internal/server/prompt.go). Same independent-struct-by-tag
	// convention as the held-commit trio. A tag drift silently degrades the
	// resume back to the placeholder — the exact defect #2570 fixes.
	HeldCommitPRTitle string `json:"held_commit_pr_title,omitempty"`
	HeldCommitPRBody  string `json:"held_commit_pr_body,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: prompt_response, exact child checkpoint only.
	HeldCommitPRBodyStatus   string `json:"held_commit_pr_body_status,omitempty"`
	HeldCommitPRBodyRawBytes *int   `json:"held_commit_pr_body_raw_bytes,omitempty"`
	// HeldCommitVerifiedTreeSHA is the gate-certified TREE object id the held
	// commit carries (E45.86 / #3621). Served ONLY alongside a
	// HeldCommitResumeKind of "push", where the runner has not yet published the
	// commit and must re-prove — byte-exactly, before touching the forge — that
	// the local held commit's tree IS the tree the committed-tree gates passed.
	// Empty on every other dispatch, including a "pr_open" resume (whose commit
	// is already on the remote and is guarded by the tip check instead).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (held_commit_verified_tree_sha)
	// MUST stay byte-identical to the backend's
	// promptResponse.HeldCommitVerifiedTreeSHA
	// (backend/internal/server/prompt.go).
	HeldCommitVerifiedTreeSHA string `json:"held_commit_verified_tree_sha,omitempty"`
	// SupportsPushResume is the BACKEND half of the E45.86 / #3621 bidirectional
	// capability handshake: true when the backend build understands the "push"
	// resume kind and will record a push-kind checkpoint. The runner arms a
	// PRE-push checkpoint and emits resume_kind ONLY when this was advertised, so
	// against an OLD backend (which omits the key and decodes false here) the
	// failure-report body stays BYTE-IDENTICAL to today and no unknown field can
	// 400 the report and strand the stage in `running`.
	//
	// The runner half travels the other way, as the RunnerCapabilitiesHeader on
	// every FetchPrompt.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (supports_push_resume) MUST stay
	// byte-identical to the backend's promptResponse.SupportsPushResume
	// (backend/internal/server/prompt.go). A tag drift decodes false, which
	// DISABLES the resume — the fail-safe direction.
	SupportsPushResume bool `json:"supports_push_resume,omitempty"`
	// HeldCommitReviewObligation is the required supplemental review a held-commit
	// resume still owes (ADR-140 (#5047) D9). Absent, null and empty lists are three
	// states: see ReviewObligation. An empty list is what proves a resume owes none.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's promptResponse.HeldCommitReviewObligation
	// (backend/internal/server/prompt.go).
	HeldCommitReviewObligation *ReviewObligation `json:"held_commit_review_obligation,omitempty"`
	// SupportsReviewObligationResume is the BACKEND half of the
	// review-obligation-resume handshake (ADR-140 (#5047) D9). An old backend omits
	// the key and decodes false here, which proves nothing about an obligation.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's promptResponse.SupportsReviewObligationResume
	// (backend/internal/server/prompt.go).
	SupportsReviewObligationResume bool `json:"supports_review_obligation_resume,omitempty"`
	// SupportsAmendmentPark is the BACKEND half of the #5412 amendment-pending
	// park handshake: the backend holds a trace whose signed manifest reads
	// amendment_park_pending at running, accepts the /pull-request outcome
	// amendment_park, and fails an agent_failure_category "C" manifest
	// category C. The runner sets the manifest flag and sends the park report
	// ONLY when this is true. An old backend omits the key and decodes false
	// here, which keeps today's path; a tag drift fails the same safe way.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's promptResponse.SupportsAmendmentPark
	// (backend/internal/server/prompt.go).
	SupportsAmendmentPark bool `json:"supports_amendment_park,omitempty"`
	// SupportsPatchCoverageOutcome is the BACKEND half of the #5825
	// patch-coverage outcome handshake: true when the backend build declares
	// patch_coverage_outcome on its /pull-request body (the success PR
	// artifact, the fixup_pushed report and the merge_candidate_verified
	// report) and records it on the matching audit rows. The handler decodes
	// with DisallowUnknownFields, so the runner sends the key ONLY when this
	// was advertised; an old backend omits the key and decodes false here,
	// which keeps every report byte-identical to today. A tag drift fails the
	// same safe way.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's promptResponse.SupportsPatchCoverageOutcome
	// (backend/internal/server/prompt.go).
	SupportsPatchCoverageOutcome bool `json:"supports_patch_coverage_outcome,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: prompt_response. Each delivery also needs a live probe.
	SupportsChildPRBodyStatus bool `json:"supports_child_pr_body_status,omitempty"`
	// EgressTargetHosts is the acceptance stage's full spec-declared
	// egress.target_hosts list (E31.4 / #1532 grammar), served ONLY on
	// acceptance-stage prompt responses (E31.7 / #1535). It is the
	// customer-controlled slot of the ADR-050 egress-proxy allow-list:
	// the runner composes egressproxy.BuildAllowlist(EgressTargetHosts,
	// backendURL) before spawning the acceptance agent. Empty on every
	// other stage type and on a spec with no egress block — the proxy
	// then admits only the model + backend hosts (fail-closed posture).
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (egress_target_hosts) MUST
	// stay byte-identical to the backend's promptResponse.EgressTargetHosts
	// (backend/internal/server/prompt.go). Same independent-struct-by-tag
	// convention as ImplementModel (#1013) and ScopeExemptions (#1229). A
	// tag drift silently drops the hosts and the acceptance agent cannot
	// reach its target — fail-closed, but loud only via the proxy denials.
	EgressTargetHosts []string `json:"egress_target_hosts,omitempty"`
	// AcceptanceProvisioner is the acceptance stage's declared
	// target.provisioner (ADR-086 decision 4 / #3796), served ONLY on
	// acceptance stages: the NAME of an operator-registered provisioner the
	// runner resolves from its own FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*
	// registry, or `none` for an externally managed target. Never command
	// text. Empty when the spec declares no target: the runner then keeps the
	// legacy FISHHAWK_ACCEPTANCE_PREVIEW_CMD behaviour.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (acceptance_provisioner) MUST
	// stay byte-identical to the backend's promptResponse.AcceptanceProvisioner
	// (backend/internal/server/prompt.go) — the same independent-struct-by-tag
	// convention as EgressTargetHosts above.
	AcceptanceProvisioner string `json:"acceptance_provisioner,omitempty"`
	// AcceptanceStageEnvironment is ADR-115's per-stage environment opt-in
	// (#4019): true when the acceptance stage's spec declares
	// target.stage_environment: true, served ONLY on acceptance stages. The
	// runner then allocates a host-local port block, exports
	// FISHHAWK_STAGE_PORT_BASE / _NAMESPACE / _ID to the named provisioner's
	// hooks and the agent, and rebinds the declared target to the allocated
	// port. Absent (false) on every other stage and on a stage that has not
	// opted in. The backend serves it only to a runner advertising
	// CapabilityStageEnvironment; any other runner is refused the prompt.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (acceptance_stage_environment)
	// MUST stay byte-identical to the backend's
	// promptResponse.AcceptanceStageEnvironment
	// (backend/internal/server/prompt.go) — the same independent-struct-by-tag
	// convention as AcceptanceProvisioner above.
	AcceptanceStageEnvironment bool `json:"acceptance_stage_environment,omitempty"`
	// AcceptanceProvision is ADR-160's spec-declared acceptance provisioner
	// (D3 / D7, #5989): the acceptance stage's target.provision argv, teardown
	// argv, budgets and the run record's repository. The backend serves it
	// ONLY for an entitled target.provision acceptance stage to a runner
	// advertising the spec-provisioner capability, and refuses the prompt
	// otherwise. The runner executes it (#5990) as the ONLY command source of
	// its stage, and advertises CapabilitySpecProvisioner only when its
	// Client.SpecProvisioners supply switch is on.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (acceptance_provision) MUST
	// stay byte-identical to the backend's promptResponse.AcceptanceProvision
	// (backend/internal/server/prompt.go); wirecontract pair
	// acceptance_provision and the golden
	// testdata/wire/acceptance_provision_prompt.json pin both sides.
	AcceptanceProvision *AcceptanceProvision `json:"acceptance_provision,omitempty"`
	// AcceptanceCriteriaIDs is the approved plan's
	// verification.acceptance_criteria ids in plan order, served ONLY on
	// acceptance-stage prompt responses (E31.7 / #1535). The runner
	// validates the shipped verdict's criteria[].id join keys against
	// this served set — an unknown id fails closed (category-B) rather
	// than pinning evidence to a criterion the plan never declared.
	// Empty when the run has no approved plan or the plan declares no
	// criteria; the runner then skips the membership check.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (acceptance_criteria_ids)
	// MUST stay byte-identical to the backend's
	// promptResponse.AcceptanceCriteriaIDs
	// (backend/internal/server/prompt.go), the same convention as
	// EgressTargetHosts above.
	AcceptanceCriteriaIDs []string `json:"acceptance_criteria_ids,omitempty"`
	// AcceptanceExpectedHeadSHA is the run's merge-candidate identity — the
	// newest reported head_sha in the backend's lineage ledger (the same
	// source as FixupExpectedHeadSHA) — served ONLY on acceptance-stage
	// prompt responses (E31.18 / #1569). The pre-spawn target-identity gate
	// compares the declared target's /healthz git_sha against it before
	// spawning the acceptance agent, so acceptance validates the merge
	// candidate rather than whatever build answers at the declared host.
	// Empty (older backend, or backend-side resolution failure) means the
	// gate FAILS the stage pre-spawn, category C, reason
	// acceptance_expected_head_unresolved, whenever the spec declares a
	// target host (#3091) — with no expectation there is nothing to verify
	// the target against, so the stage would otherwise validate whatever
	// build answers at the shared slot and record a verdict bound to no
	// tree. A stage declaring NO target hosts is unaffected: the gate skips
	// before that check. Decoded here; the gate consumer in main.go's
	// acceptance pre-spawn block is the E31.18 sibling slice.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag
	// (acceptance_expected_head_sha) MUST stay byte-identical to the
	// backend's promptResponse.AcceptanceExpectedHeadSHA
	// (backend/internal/server/prompt.go), the same convention as
	// EgressTargetHosts above. A tag drift silently drops the expectation —
	// which since #3091 HARD-FAILS every declared-target acceptance dispatch
	// category-C rather than degrading it to an unverifiable warn, so the
	// drift is loud but total.
	AcceptanceExpectedHeadSHA string `json:"acceptance_expected_head_sha,omitempty"`
	// ForgeWrites is the backend's forge-write policy for the stage (E72.13 /
	// #3500): "deny" when the backend is in dev mode (a dev-only surface is
	// mounted — `scripts/dev preview`), empty otherwise. The pre-spawn
	// forge-writes gate in main.go (the slice-1 sibling) refuses the stage
	// on "deny" — runner_failed forge_writes_denied, category C — before any
	// agent spawn, push or PR open. Decoded here.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (forge_writes) MUST stay
	// byte-identical to the backend's promptResponse.ForgeWrites
	// (backend/internal/server/prompt.go), the same convention as
	// AcceptanceExpectedHeadSHA above. A tag drift silently drops the deny
	// and the gate falls open to the env-only source.
	ForgeWrites string `json:"forge_writes,omitempty"`
	// Replayable scenario corpus inputs (E72.4 / #3328), served ONLY on
	// acceptance stages. AcceptanceRunBranch is the run branch the acceptance
	// runner pushes its scenario-corpus commit to (empty → persist_skipped,
	// no_run_branch, and the retirement-drop report fires when retirements
	// were served). AcceptancePullRequestNumber is the run's PR number (0 =
	// unresolvable; recorded as the scenario's origin.pr, NEVER substituted
	// with the issue number). AcceptanceCriteria is the effective criteria set
	// scenario.Compose reads. AcceptanceRetiredScenarios is the FULL approved
	// retirement entry list (reason intact) merged into retired.yaml.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
	// the backend's promptResponse (backend/internal/server/prompt.go); the
	// element types pair with the backend's acceptanceCriterionEntry /
	// retiredScenarioEntry in the wirecontract manifest. A tag drift silently
	// drops a retirement or the origin PR.
	AcceptanceRunBranch         string                     `json:"acceptance_run_branch,omitempty"`
	AcceptancePullRequestNumber int                        `json:"acceptance_pull_request_number,omitempty"`
	AcceptanceCriteria          []AcceptanceCriterionEntry `json:"acceptance_criteria,omitempty"`
	AcceptanceRetiredScenarios  []scenario.RetiredEntry    `json:"acceptance_retired_scenarios,omitempty"`
	// AcceptanceIssueNumber is the run's trigger issue number (scope amendment
	// 604519dc on E72.4 / #3328): the key of every recorded scenario id
	// (`scenario:issue-<N>/<criterion-id>`) and its origin.issue. 0 = no issue
	// trigger, in which case nothing is recorded — the PR number is NEVER
	// substituted. Tag mirrors promptResponse.AcceptanceIssueNumber.
	AcceptanceIssueNumber int `json:"acceptance_issue_number,omitempty"`
}

// FixupApplyPatch is one entry in FetchedPrompt.FixupApplyPatches: a single
// routed concern's reviewer-emitted unified diff (#1165). The patch carries its
// own file paths in the diff headers. The json tag (patch) is byte-identical to
// the backend's fixupApplyPatch struct, the runner↔backend wire contract for
// the deterministic apply-list.
type FixupApplyPatch struct {
	Patch string `json:"patch"`
}

// ScopeFile is one entry in FetchedPrompt.ScopeFiles: a declared path
// plus its per-file operation (create/modify/delete). Mirrors the
// backend's scope_files response shape and the standard_v1 plan
// scope.files entries.
type ScopeFile struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
}

// BindingAssertion is one entry in FetchedPrompt.BindingAssertions: a
// typed, operator-declared deterministic substring check (#1171). v0
// types are file_contains and test_asserts (the type field is a plain
// string — an open enum validated backend-side at declaration time, so
// the runner treats both identically and a future type decodes without a
// wire-shape break). The json tags (type/path/literal) are byte-identical
// to the backend's bindingAssertion struct, the runner↔backend wire
// contract for the declaration round-trip.
type BindingAssertion struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	Literal string `json:"literal"`
}

// Counterfactual mutation kinds carried on CounterfactualSpec.MutationKind.
const (
	CounterfactualMutationReplace = "replace"
	CounterfactualMutationPatch   = "patch"
)

// CounterfactualSpec is one entry in FetchedPrompt.Counterfactuals (E85.3 /
// #4143): an approved-plan counterfactual FLATTENED by the backend. Index is
// the entry's position in the plan's counterfactuals array — the join key the
// runner's observation carries back. MutationKind is "replace" (Find is
// replaced by Replace; an empty Replace deletes the match) or "patch" (Patch
// is a unified diff confined to ControlPath). TestRun is the go test -run
// selector and TestPackage the repo-relative package path. Expect is "red".
// The backend validated the plan, but the runner re-validates every entry
// before executing it.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names AND options) MUST stay
// byte-identical to the backend's counterfactualSpec
// (backend/internal/server/prompt.go) — the counterfactual_spec ModeExact pair
// in backend/internal/wirecontract, plus the shared golden
// testdata/wire/counterfactual_spec.json both modules' tests read.
type CounterfactualSpec struct {
	Index        int    `json:"index"`
	ControlPath  string `json:"control_path"`
	MutationKind string `json:"mutation_kind"`
	Find         string `json:"find,omitempty"`
	Replace      string `json:"replace"`
	Patch        string `json:"patch,omitempty"`
	TestRun      string `json:"test_run"`
	TestPackage  string `json:"test_package"`
	Expect       string `json:"expect"`
}

// ScopeExemption is one entry in FetchedPrompt.ScopeExemptions: an
// operator-justified declared-scope.files path the runner subtracts from the
// #1151 scope-completeness shortfall (#1229). The json tags (path/reason) are
// byte-identical to the backend's scopeExemption struct, the runner↔backend
// wire contract for the exempt_scope_files round-trip (approve-request →
// plan_reused_from audit payload → prompt-response → this decoder). This
// mirrors the BindingAssertion (#1171) and ScopeFile (#824) cross-module
// convention: each module defines its own struct agreeing by json tag, so a
// tag drift surfaces in review against this documented counterpart.
type ScopeExemption struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ReviewObligation is a required supplemental review's recovery state, bound to
// a recorded head and attempt (ADR-140 (#5047) D9). An absent or null list is
// unknown, an empty list is known none and a non-empty list is known required.
// That is why the list has no omitempty: `[]` must reach the wire.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names and the absence of omitempty)
// MUST stay byte-identical to the backend's reviewObligation
// (backend/internal/server/review_recovery.go). The shared bytes are the sections
// of testdata/wire/review_obligation_wire.json.
type ReviewObligation struct {
	HeadSHA                     string           `json:"head_sha"`
	StageAttempt                string           `json:"stage_attempt"`
	SupplementalScopeExemptions []ScopeExemption `json:"supplemental_scope_exemptions"`
}

// DiffCoverageConfig is the stage's spec-declared `diff_coverage`
// constraint (workflow-v1.6, ADR-059 / #1888) as the backend echoes it.
//
// Format empty means "lcov" — the schema default and the only v1.6 member.
// BaseRef empty means the run's base branch, which the RUNNER resolves at
// measurement time (--base-branch > GITHUB_REF_NAME > "main"); an empty ref
// never reaches git.
//
// The json tags are byte-identical to the backend's diffCoverageConfig, the
// same cross-module convention as ScopeExemption / BindingAssertion /
// ScopeFile: each module defines its own struct agreeing by json tag, so a
// drift surfaces in review against this documented counterpart — and is
// caught by the decode test that feeds the backend's literal field names.
type DiffCoverageConfig struct {
	Command            string `json:"command"`
	ReportPath         string `json:"report_path"`
	Format             string `json:"format,omitempty"`
	MinNewLineCoverage int    `json:"min_new_line_coverage"`
	BaseRef            string `json:"base_ref,omitempty"`
}

// GateContainerConfig is a stage's effective workflow-v2 `gate_container`
// declaration (E51.3 / #2136) as the backend echoes it: exactly one source —
// Image, OR Dockerfile + Context (repository-relative) — plus Source, the
// level that declared it ("stage" or "workflow"). The backend's schema
// enforces the exactly-one-source rule and the path shape; the runner's
// gateiso image policy re-checks the request before any pull or build.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names AND options) MUST stay
// byte-identical to the backend's gateContainerConfig
// (backend/internal/server/prompt.go) — the gate_container_config ModeExact
// pair in backend/internal/wirecontract, plus the shared golden
// testdata/wire/gate_container_prompt.json.
type GateContainerConfig struct {
	Image      string `json:"image,omitempty"`
	Dockerfile string `json:"dockerfile,omitempty"`
	Context    string `json:"context,omitempty"`
	Source     string `json:"source"`
}

// SliceGateConfig is FetchedPrompt.SliceGate (#5498). FullGatePaths are
// root-anchored doublestar patterns (the workflow spec path, the declared
// global surface, doc-check inputs and opaque paths): a scope path matching
// one forces the full gate. InertPaths are the declared-inert patterns.
// UnavailableReason, when set, is the only member (surface_undeclared,
// invalid_surface:<entry>, surface_incomplete or surface_unreadable) and the
// runner runs the full gate with it as the reason.
//
// CROSS-MODULE WIRE CONTRACT: the json tags (names AND options) MUST stay
// byte-identical to the backend's sliceGateConfig
// (backend/internal/server/prompt.go) — the slice_gate_config ModeExact pair
// in backend/internal/wirecontract, plus the shared golden
// testdata/wire/slice_gate_prompt.json.
type SliceGateConfig struct {
	FullGatePaths     []string `json:"full_gate_paths,omitempty"`
	InertPaths        []string `json:"inert_paths,omitempty"`
	UnavailableReason string   `json:"unavailable_reason,omitempty"`
}

// FetchPrompt calls GET /v0/stages/{stage_id}/prompt with an
// X-Fishhawk-Signature signed with the per-run signing key. The
// canonical message is sha256("prompt:" + stage_id) — same shape
// the backend re-derives in promptCanonicalMessage. Bound-to-stage
// scope means a leaked signature can't be replayed against another
// stage within the same run's TTL.
//
// 501 (the backend hasn't implemented a prompt template for this
// stage type yet) and 401 (signature rejected) are non-retryable
// and bubble up directly. 5xx are retryable up to MaxRetries with
// the same backoff policy as ShipTrace.
func (c *Client) FetchPrompt(ctx context.Context, args FetchPromptArgs) (*FetchedPrompt, error) {
	if args.StageID == "" {
		return nil, errors.New("upload: empty stage id")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	digest := sha256.Sum256([]byte("prompt:" + args.StageID))
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/stages/%s/prompt",
		c.BaseURL, url.PathEscape(args.StageID))

	maxRetries, backoff := c.retryPolicy()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("upload: build request: %w", err)
		}
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		req.Header.Set("Accept", "application/json")
		// Runner half of the E45.86 / #3621 capability handshake, on EVERY prompt
		// fetch. See RunnerCapabilitiesHeader.
		req.Header.Set(RunnerCapabilitiesHeader, c.capabilitiesValue())
		req.Header.Set(childPRHeader, "v1")
		if args.StageExecution != "" {
			req.Header.Set(StageExecutionHeader, args.StageExecution)
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: fetch prompt: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusOK:
			var out FetchedPrompt
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("upload: decode response: %w", err)
			}
			return &out, nil
		case resp.StatusCode == http.StatusUnauthorized:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusNotImplemented:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedStage, detail)
		case resp.StatusCode == http.StatusConflict:
			err := conflictError("fetch prompt", resp)
			_ = resp.Body.Close()
			return nil, err
		case resp.StatusCode >= 500:
			lastErr = statusError("fetch prompt", resp)
			_ = resp.Body.Close()
			continue
		default:
			lastErr = statusError("fetch prompt", resp)
			_ = resp.Body.Close()
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("upload: fetch prompt exhausted retries: %w", lastErr)
}

// Failure-report body caps (#1791). The backend's POST
// /v0/runs/{id}/pull-request and reap-failure endpoints both cap the request
// body at 32*1024 bytes (backend/internal/server/pullrequest.go
// maxPullRequestBundleBytes and reap_failure.go maxReapFailureBodyBytes) and
// reject an oversized body 413 body_too_large. A category-B implement failure
// whose reason embedded the entire multi-module verify output blew past that
// cap, so the in-band failure report never landed and the stage was stranded
// 'running'. MaxFailureReportReasonBytes bounds a normal 'failed' report's
// reason with headroom under 32*1024 for the JSON envelope;
// AggressiveFailureReportReasonBytes is the far smaller cap the bounded post-4xx
// retry re-marshals with when even the normal cap was still rejected.
const (
	MaxFailureReportReasonBytes        = 30 * 1024
	AggressiveFailureReportReasonBytes = 2 * 1024
)

// Held-commit PR-text caps (#2570). A park / checkpoint report now carries the
// agent-authored PR title + body so a held-commit RESUME opens a real pull
// request instead of the `chore: fishhawk implement stage <id>` placeholder.
// That text is agent-authored and unbounded, so it must be budgeted against the
// SAME 32*1024 request-body cap the reason is: an oversized body would 413
// body_too_large and strand the stage in `running` — strictly worse than the
// placeholder this carries the text to avoid.
//
// MaxPullRequestReportBytes MIRRORS the backend's maxPullRequestBundleBytes
// (backend/internal/server/pullrequest.go). The backend rejects a body STRICTLY
// GREATER than that, so a report marshalling to exactly this many bytes is
// accepted. MinFailureReportReasonBytes is the floor the reason yields down to
// before the PR text starts being dropped — below it the operator's failure
// diagnosis stops being useful.
// MinHeldCommitPRBodyBytes is the floor the recovered PR body TRUNCATES toward
// before it is dropped wholesale. A body that no longer fits is shrunk to the
// largest fitting prefix rather than deleted, so an escape-heavy `## Summary`
// still reaches the resume instead of degrading it to the synthesized fallback;
// below this floor the surviving fragment is not worth the bytes and the whole
// field yields to the reason.
const (
	MaxHeldCommitPRTitleBytes   = 300
	MaxHeldCommitPRBodyBytes    = 8 * 1024
	MinHeldCommitPRBodyBytes    = 512
	MinFailureReportReasonBytes = 4 * 1024
	MaxPullRequestReportBytes   = 32 * 1024
)

// heldCommitPRBodyTruncationMarker is appended to a PR body the size budget
// truncated, so the operator reading the resumed pull request can tell the
// narrative is a fragment rather than everything the agent wrote.
const heldCommitPRBodyTruncationMarker = "\n\n_[truncated by the runner to fit the report size cap]_"

// clampRunes bounds s to at most max BYTES, cutting back to a rune boundary
// (#2570). Rune-safety is load-bearing for the size budget, not just for
// correctness of the text: a cut that split a multi-byte character would leave
// invalid UTF-8, and encoding/json replaces each invalid byte with U+FFFD —
// THREE bytes on the wire for one — so a byte-exact clamp could GROW the
// serialized payload it exists to bound.
func clampRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// marshalOverflow reports how many bytes v's JSON encoding exceeds max by
// (negative or zero when it fits), and false when v cannot be marshalled.
//
// MEASURING THE SERIALIZED FORM IS THE WHOLE POINT (#2570). Budgeting raw
// string lengths is wrong: encoding/json HTML-escapes by default, so each `<`,
// `>` and `&` becomes a six-byte `<`-style escape, a backslash doubles, and
// a control character expands to `\uXXXX`. A title/body/reason set that measures
// comfortably under the cap by len() can be several times over it once
// marshalled — which is exactly the 413 this budget exists to prevent.
func marshalOverflow(v any, max int) (int, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return 0, false
	}
	return len(b) - max, true
}

// shrinkHeldCommitPRBody shrinks the recovered PR body *prBody carries, in
// place, until envelope's MARSHALLED form fits maxBytes — reporting whether it
// now fits.
//
// TRUNCATE BEFORE DROPPING (#2570). The captured `## Summary` is the whole point
// of carrying PR text through a park: dropping it wholesale because its ESCAPED
// form overshot the budget degrades the resume to the synthesized fallback even
// though a shorter prefix would have fit.
//
// The retained length is found by BINARY SEARCH over the original text, each
// candidate MEASURED as marshalled bytes (see marshalOverflow) rather than
// estimated from raw lengths — the escape expansion is per-character and wildly
// non-uniform (six bytes for `<`, one for a letter), so no arithmetic on raw
// lengths can predict where the cut lands. The search keeps the LARGEST fitting
// prefix; a single overflow-sized cut would converge on the floor and throw away
// narrative that fits.
//
// Every candidate is cut on a rune boundary (clampRunes), because invalid UTF-8
// is re-encoded as a THREE-byte U+FFFD per bad byte and could GROW the payload
// this bounds. When not even MinHeldCommitPRBodyBytes of retained text fits, the
// original is restored and false is reported, leaving the field for the caller's
// drop rung.
func shrinkHeldCommitPRBody(envelope any, prBody *string, maxBytes int) bool {
	fits := func() bool {
		over, ok := marshalOverflow(envelope, maxBytes)
		return ok && over <= 0
	}
	if fits() {
		return true
	}

	original := *prBody
	lo, hi := MinHeldCommitPRBodyBytes, len(original)
	best := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		*prBody = clampRunes(original, mid) + heldCommitPRBodyTruncationMarker
		if fits() {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 0 {
		*prBody = original
		return false
	}
	*prBody = clampRunes(original, best) + heldCommitPRBodyTruncationMarker
	return true
}

// shrinkFailureBodyFields shrinks a failure report in place until its MARSHALLED
// form fits maxBytes, returning false only when even the emptied-field envelope
// does not fit (#2570). The ladder yields the least valuable field first:
//
//  0. Apply the nominal clamps unconditionally — reason to
//     MaxFailureReportReasonBytes (today's behavior, byte-for-byte), PR title and
//     body to their own caps. A report that fits after this rung is byte-identical
//     to what the pre-#2570 runner shipped whenever the PR text is absent.
//  1. Yield the REASON down toward MinFailureReportReasonBytes, shrinking by the
//     MEASURED marshalled overflow each pass (never by a raw-length delta — see
//     marshalOverflow) and re-measuring, so the loop converges on the real
//     serialized size however the text escapes.
//  2. TRUNCATE the PR body to the largest prefix that fits, measured the same
//     way (shrinkHeldCommitPRBody). A fragment of the agent's `## Summary` is
//     worth far more to the resumed pull request than the synthesized fallback
//     dropping it entirely would force.
//  3. Drop the PR body, then the PR title. Recovered narrative is the expendable
//     field: losing it costs a placeholder PR, losing the reason costs the
//     operator the diagnosis of why the stage failed at all.
//  4. Shrink the reason BELOW its floor, halving until it fits or empties. Only
//     reachable when the envelope alone (outcome/category/checkpoint SHAs) plus a
//     4 KiB reason still exceeds the cap.
//  5. Shrink exhausted: even the empty-field envelope is over. Report false so
//     the caller ships the un-shrinkable body and lets the backend's 413 (and the
//     bounded aggressive retry) decide, rather than silently claiming a fit.
func shrinkFailureBodyFields(body *pullRequestFailureBody, maxBytes int) bool {
	body.Reason = TruncateReason(body.Reason, MaxFailureReportReasonBytes)
	body.Title = clampRunes(body.Title, MaxHeldCommitPRTitleBytes)
	body.PRBody = clampRunes(body.PRBody, MaxHeldCommitPRBodyBytes)

	fits := func() bool {
		over, ok := marshalOverflow(body, maxBytes)
		return ok && over <= 0
	}
	if fits() {
		return true
	}

	// Rung 1: the reason yields to its floor.
	for {
		over, ok := marshalOverflow(body, maxBytes)
		if !ok {
			return false
		}
		if over <= 0 {
			return true
		}
		next := len(body.Reason) - over
		if next < MinFailureReportReasonBytes {
			next = MinFailureReportReasonBytes
		}
		if next >= len(body.Reason) {
			break
		}
		body.Reason = TruncateReason(body.Reason, next)
	}

	// Rung 2: the recovered PR body truncates to what fits.
	if shrinkHeldCommitPRBody(body, &body.PRBody, maxBytes) {
		return true
	}

	// Rung 3: drop the recovered PR text.
	body.PRBody = ""
	if fits() {
		return true
	}
	body.Title = ""
	if fits() {
		return true
	}

	// Rung 4: the reason yields below its floor.
	for n := MinFailureReportReasonBytes / 2; n >= 1; n /= 2 {
		body.Reason = TruncateReason(body.Reason, n)
		if fits() {
			return true
		}
	}
	body.Reason = ""

	// Rung 5: shrink exhausted.
	return fits()
}

// shrinkParkBodyFields is the park-report sibling of shrinkFailureBodyFields
// (#2570). A park body carries no reason, so the ladder is the two PR-text
// clamps, then TRUNCATING the body to what fits, then dropping the body and the
// title when the shortfall lists alone push the marshalled form past the cap.
// Returns false when even the PR-text-free body is over — the shortfall lists
// are the park's whole payload and are never dropped, so that case is the
// caller's to surface.
func shrinkParkBodyFields(body *pullRequestScopeParkBody, maxBytes int) bool {
	body.Title = clampRunes(body.Title, MaxHeldCommitPRTitleBytes)
	body.PRBody = clampRunes(body.PRBody, MaxHeldCommitPRBodyBytes)

	fits := func() bool {
		over, ok := marshalOverflow(body, maxBytes)
		return ok && over <= 0
	}
	if fits() {
		return true
	}
	if shrinkHeldCommitPRBody(body, &body.PRBody, maxBytes) {
		return true
	}
	body.PRBody = ""
	if fits() {
		return true
	}
	body.Title = ""
	return fits()
}

// TruncateReason bounds s to at most max bytes for a failure-report field
// (#1791). When s already fits it is returned byte-identical. Otherwise the
// middle is elided — a head + a "\n… [truncated N bytes] …\n" marker + a tail —
// so BOTH the leading failure classification and the trailing verify summary
// survive, and the returned length never exceeds max. The full untruncated text
// still reaches the trace bundle and the local log; only the wire report shrinks.
func TruncateReason(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	const markerFmt = "\n… [truncated %d bytes] …\n"
	// Size the head/tail budget against the marker rendered with the LARGEST
	// possible elided count (len(s)); the real marker cannot have more digits,
	// so the final head+marker+tail can only be <= max.
	upper := fmt.Sprintf(markerFmt, len(s))
	keep := max - len(upper)
	if keep <= 0 {
		// max is too small to fit even the marker — hard byte-truncate so the
		// contract (len(result) <= max) still holds.
		return s[:max]
	}
	head := keep / 2
	tail := keep - head
	elided := len(s) - head - tail
	marker := fmt.Sprintf(markerFmt, elided)
	return s[:head] + marker + s[len(s)-tail:]
}

// agentOutputInvalidCodes is the set of backend 400 error codes that mean
// "the AGENT's output is bad", as opposed to "the request was bad". Every one
// of them is already a category-B stage failure on the backend side — the
// handler transitions the stage to failed-B BEFORE writing the 400 — so the
// runner must agree, or the two halves of one event disagree on the category.
//
// Sources (backend): plan_invalid and clarification_request_invalid in
// backend/internal/server/plan.go; grooming_report_invalid and
// grooming_report_stage_invalid in backend/internal/server/grooming_report.go;
// upkeep_report_invalid and upkeep_report_stage_invalid in
// backend/internal/server/upkeep_report.go (E79 / #3921); comms_report_invalid
// and comms_report_stage_invalid (E81.5 / #3775) are FORWARD DECLARATIONS that
// the phase-5 comms_report ingest handler (#4015) must emit verbatim, or a bad
// comms report degrades to category-C. plan_ticket_mismatch
// (backend/internal/server/plan_ticket_guard.go, #4067) is the cross-kind
// ticket guard: the uploaded artifact's ticket_reference names a different
// issue than the run's issue:N trigger, checked before kind routing, and the
// backend fails the stage category-B before writing it. All nine arrive on
// the SAME endpoint — POST /v0/runs/{run_id}/plan routes by the artifact's
// top-level "kind" discriminator (#2833).
//
// This is a NAMED list, not a blanket: an unlisted 400 (validation_failed on a
// malformed path or query) stays a generic error and maps to category-C.
var agentOutputInvalidCodes = map[string]struct{}{
	"plan_invalid":                  {},
	"grooming_report_invalid":       {},
	"grooming_report_stage_invalid": {},
	"upkeep_report_invalid":         {},
	"upkeep_report_stage_invalid":   {},
	"comms_report_invalid":          {},
	"comms_report_stage_invalid":    {},
	"clarification_request_invalid": {},
	"plan_ticket_mismatch":          {},
}

// isAgentOutputInvalid reports whether a 400 response body names one of the
// agent-output-invalid codes.
//
// It EXACT-MATCHES the code out of the backend's error envelope
// ({"error":{"code":…,"message":…}}, backend/internal/server/errors.go) rather
// than substring-scanning the whole body, because `message` is FREE TEXT: a
// validation_failed response whose human-readable message merely mentions
// plan_invalid would otherwise be misclassified permanent-B and never retried.
//
// FALLBACK: when the body yields no envelope code at all — a proxy-injected
// error page, an older/flat {"code":…} shape, a body whose `error` member never
// arrived — it degrades to the historical substring check. The fallback exists
// so a classification never gets WEAKER than it was before exact-match landed:
// losing category-B on a genuinely-invalid artifact would turn a permanent
// failure into a retry loop against a backend that already failed the stage. It
// is the strictly-less-precise path and only runs when the precise one has
// nothing to read.
func isAgentOutputInvalid(body string) bool {
	if code, ok := errorEnvelopeCode(body); ok {
		_, listed := agentOutputInvalidCodes[code]
		return listed
	}
	for code := range agentOutputInvalidCodes {
		if strings.Contains(body, code) {
			return true
		}
	}
	return false
}

// errorEnvelopeCode extracts error.code from the backend's error envelope
// ({"error":{"code":…,"message":…}}) with a STREAMING token walk, and reports
// whether it found one.
//
// It does NOT use json.Unmarshal, and that is the whole point. Unmarshal needs
// a COMPLETE, well-formed document, so it fails on any body the classification
// read truncated — and truncation is exactly the case that matters here. A
// rejection whose free-text `message` (or `details`) runs past
// classifyBodyLimit decodes to nothing under Unmarshal and falls through to the
// substring scan, re-opening the very collision the exact match exists to
// close: a validation_failed envelope whose message merely MENTIONS
// plan_invalid gets classified permanent-B and is never retried (#2833 fix-up).
//
// The token walk stops the instant it has read error.code, so a valid envelope
// is classified from its exact code REGARDLESS of the total response length —
// only the code member has to land inside the read window, and it always does:
// the backend declares Code as errorBody's FIRST field
// (backend/internal/server/errors.go) and encoding/json emits struct fields in
// declaration order, so `code` is the leading member of the `error` object with
// nothing ahead of it that could push it past the limit.
//
// Returns ("", false) when the body is not that envelope at all, or when the
// code member did not arrive inside the window — the caller then degrades to
// the substring fallback.
func errorEnvelopeCode(body string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(body))
	if !consumeObjectStart(dec) {
		return "", false
	}
	for {
		key, ok := nextObjectKey(dec)
		if !ok {
			return "", false
		}
		if key != "error" {
			if !skipJSONValue(dec) {
				return "", false
			}
			continue
		}
		if !consumeObjectStart(dec) {
			return "", false
		}
		for {
			member, ok := nextObjectKey(dec)
			if !ok {
				return "", false
			}
			if member != "code" {
				if !skipJSONValue(dec) {
					return "", false
				}
				continue
			}
			tok, err := dec.Token()
			if err != nil {
				return "", false
			}
			code, ok := tok.(string)
			if !ok || code == "" {
				return "", false
			}
			return code, true
		}
	}
}

// consumeObjectStart reads one token and reports whether it opened an object.
func consumeObjectStart(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	d, ok := tok.(json.Delim)
	return ok && d == '{'
}

// nextObjectKey reads the next member name of the object being walked. It
// reports false at the object's closing '}' and on any error — including the
// io.ErrUnexpectedEOF a truncated body produces, which is a normal outcome
// here rather than a defect.
func nextObjectKey(dec *json.Decoder) (string, bool) {
	tok, err := dec.Token()
	if err != nil {
		return "", false
	}
	name, ok := tok.(string)
	return name, ok
}

// skipJSONValue consumes the value at the decoder's cursor, descending through
// nested objects and arrays, so the walk resumes on the next member name.
func skipJSONValue(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return true // a scalar is consumed whole
	}
	if d != '{' && d != '[' {
		return false
	}
	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return true
}

// classifyBodyLimit bounds the body read used for error-code classification,
// so a pathological response can never be buffered whole.
//
// It is larger than briefBodyLimit because a 256-byte read can truncate the
// envelope BEFORE its `code` member on a body that pads the head (and because
// the brief excerpt is deliberately short for error messages). It does NOT have
// to hold the WHOLE envelope: errorEnvelopeCode walks tokens and stops at
// error.code, so a message or details field running past this limit is simply
// never read rather than failing a decode. What the limit must contain is the
// code member alone, which the backend emits first.
const classifyBodyLimit = 8 << 10

// briefBodyLimit is the excerpt length surfaced in client error messages.
const briefBodyLimit = 256

// readClassifiableBody reads up to classifyBodyLimit bytes of resp.Body and
// returns (brief, full). brief is the trimmed first briefBodyLimit bytes —
// byte-identical to readBriefBody's output, so error-message shape is
// unchanged. full is the larger read, used ONLY for decoding the error
// envelope. Caller is responsible for closing resp.Body.
func readClassifiableBody(resp *http.Response) (brief, full string) {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, classifyBodyLimit))
	head := b
	if len(head) > briefBodyLimit {
		head = head[:briefBodyLimit]
	}
	return string(bytes.TrimSpace(head)), string(bytes.TrimSpace(b))
}

// readBriefBody returns the first 256 bytes of resp.Body as a
// string, useful for surfacing backend error envelopes in client
// errors without unbounded log lines. Caller is responsible for
// closing resp.Body.
func readBriefBody(resp *http.Response) string {
	r := io.LimitReader(resp.Body, briefBodyLimit)
	b, _ := io.ReadAll(r)
	return string(bytes.TrimSpace(b))
}

// statusError renders a non-2xx response into an error including
// the status text and a short body excerpt. Centralized so every
// non-success path produces a uniform error message.
func statusError(op string, resp *http.Response) error {
	return statusErrorFromBody(op, resp, readBriefBody(resp))
}

// StageExecutionHeader names the attempt of the stage a prompt request, a trace
// or a plan upload belongs to. Byte-identical to the backend's stageExecutionHeader
// (backend/internal/server/plan_execution.go), as are the two words a prompt
// request can send instead of a number.
const (
	StageExecutionHeader = "X-Fishhawk-Stage-Execution"
	// StageExecutionManual: a person started the runner for whatever attempt is
	// current.
	StageExecutionManual = "manual"
	// StageExecutionUnknown: the host named no attempt.
	StageExecutionUnknown = "unknown"
)

var (
	// ErrStageAttemptSuperseded is returned when the stage was reopened after this
	// runner was started. Nothing the runner still has counts for the stage, its
	// failure included.
	ErrStageAttemptSuperseded = errors.New("upload: the stage is in a later attempt")

	// ErrStageAttemptRequired is returned when the backend cannot tell which
	// attempt this runner belongs to.
	ErrStageAttemptRequired = errors.New("upload: the backend does not know which attempt of the stage this runner belongs to")
)

// conflictError renders a 409. The two attempt refusals become their own errors
// and carry the backend's whole message, because it names the remedy.
func conflictError(op string, resp *http.Response) error {
	brief, full := readClassifiableBody(resp)
	code, _ := errorEnvelopeCode(full)
	kind := map[string]error{
		"stage_attempt_superseded": ErrStageAttemptSuperseded,
		"stage_attempt_required":   ErrStageAttemptRequired,
	}[code]
	if kind == nil {
		return statusErrorFromBody(op, resp, brief)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(full), &body) != nil || body.Error.Message == "" {
		return fmt.Errorf("%w: %s", kind, brief)
	}
	return fmt.Errorf("%w: %s: %s", kind, code, body.Error.Message)
}

// statusErrorFromBody is statusError for a caller that has already read the
// excerpt, because a response body can be read only once.
func statusErrorFromBody(op string, resp *http.Response, body string) error {
	if body == "" {
		body = "(no body)"
	}
	return fmt.Errorf("upload: %s: %s: %s",
		op, strconv.Itoa(resp.StatusCode), body)
}

// ReachabilityHeader is the request header ShipPlan carries the advisory
// symbol-reachability sweep result in (#2056, E50.4). The result CANNOT ride
// inside the POST body: the body is the standard_v1 plan artifact, verified
// against the Ed25519 signature and stored verbatim, so any extra bytes would
// corrupt the plan. It rides in this header instead — an advisory side channel
// the server reads fail-open. The header name MUST stay byte-identical to the
// backend's reachabilityHeader constant (backend/internal/server/
// plan_reachability.go); a drift silently disables the advisory.
const ReachabilityHeader = "X-Fishhawk-Plan-Reachability"

// PlanSeedHeader is the request header ShipPlan carries the PLAN SEED in
// (#4436): the commit the plan agent's working tree sat at when the agent
// started. The backend records it as plan_generated.seed_sha and exports the
// plan review's read-only tree there, never at the shared checkout's HEAD.
// Like ReachabilityHeader it rides beside the signed body and is NOT covered by
// X-Fishhawk-Signature. CROSS-MODULE twin of the backend's planSeedHeader
// (backend/internal/server/plan_review_seed.go); both are pinned to the shared
// fixture testdata/wire/plan_seed_header.json, so a drift fails both modules'
// tests instead of silently degrading every plan review to diff-only.
const PlanSeedHeader = "X-Fishhawk-Plan-Seed-SHA"

// RunnerCapabilitiesHeader is the request header FetchPrompt carries the
// RUNNER half of the E45.86 / #3621 capability handshake on — modelled on the
// ReachabilityHeader precedent above. It is a comma-separated token list
// describing what THIS runner BINARY understands, so the backend never serves
// a resume shape an older runner would mishandle.
//
// It is a per-CLIENT property, not a per-call option: FetchPrompt sets it on
// every prompt fetch, and ShipPullRequest on every ship request (#5647, where
// the backend records the merge-candidate-train-verify token as the
// SELF-ASSERTED runner_train_capability observation), with no arg threading.
// Every token is a BUILD-TIME property (runnerCapabilities) except
// CapabilitySpecProvisioner, which is a LAUNCH-TIME operator choice: it is
// appended only when the client's SpecProvisioners supply switch is on
// (ADR-160 D3, #5990), so one binary advertises it on one host and not on
// another, but every client of one runner process agrees. An older binary that
// omits a token is never served the shape that token gates: the backend
// declines to serve a push-kind checkpoint AT ALL (not a degraded pr_open,
// which would open a PR on a branch that was never pushed), and it REFUSES a
// live merge-candidate verify pass (409 runner_capability_missing) rather than
// serve it to a runner that would run a plain agent pass instead, and it
// declines a decomposition child's push resume to a runner without
// CapabilityChildPushResume rather than risk a standalone PR for the slice, and
// it declines a non-empty required review obligation to a runner without
// CapabilityReviewObligationResume rather than lose that review.
//
// WIRE VALUE: byte-identical to the backend's runnerCapabilitiesHeader
// (backend/internal/server/prompt.go).
const RunnerCapabilitiesHeader = "X-Fishhawk-Runner-Capabilities"

// CapabilityPushResume is the RunnerCapabilitiesHeader token for the E45.86 /
// #3621 push-failure resume: this runner understands
// held_commit_resume_kind:"push" and its consume-side guards.
//
// WIRE VALUE: byte-identical to the backend's capabilityPushResume
// (backend/internal/server/prompt.go). A drift silently disables the resume,
// which is the fail-safe direction.
const CapabilityPushResume = "push-resume"

// CapabilityMergeCandidateVerify is the RunnerCapabilitiesHeader token for the
// ADR-090 merge-candidate verify-only pass (#4183): this runner understands
// the merge_candidate_verify_* prompt fields and runs the declared verify
// command instead of an agent. A runner that omits it is REFUSED a live pass.
//
// WIRE VALUE: byte-identical to the backend's capabilityMergeCandidateVerify
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every runner is
// refused the pass and nothing runs an agent.
const CapabilityMergeCandidateVerify = "merge-candidate-verify"

// CapabilityChildPushResume is the RunnerCapabilitiesHeader token for the
// decomposition-child push resume (E55.16 / #3916): this runner's
// openHeldCommitPR carries the E72.60 / #4079 decomposition-child arm, so a
// child push resume publishes the slice branch, reports `pushed` and NEVER
// opens a PR, and every non-push kind is refused for a child. A runner that
// omits it is served no push resume for a decomposition child at all (the
// retry is an ordinary agent re-run), because a binary that advertises only
// CapabilityPushResume may predate that arm and open a standalone PR for the
// slice branch — the #3910 mechanism.
//
// WIRE VALUE: byte-identical to the backend's capabilityChildPushResume
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every child push
// resume is declined and the agent re-runs.
const CapabilityChildPushResume = "child-push-resume"

// CapabilityReverifyResume is the RunnerCapabilitiesHeader token for the
// verify-failure resume (#4190): this runner understands
// held_commit_resume_kind:"reverify" and its consume arm, which re-runs the
// reproducible pre-push gates and ONE full-form committed-tree verify over the
// pinned verify-head commit instead of re-running the agent, then publishes a
// DCO-signed commit of the same tree and parent. A runner that omits it is
// served no reverify checkpoint at all (runner_capability_absent), so the retry
// is an ordinary agent re-run. It is advertised ONLY by a binary that carries
// the consume arm (run()'s reverify intercept and runReverifyResume).
//
// WIRE VALUE: byte-identical to the backend's capabilityReverifyResume
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every reverify
// checkpoint is declined and the agent re-runs.
const CapabilityReverifyResume = "reverify-resume"

// CapabilityReviewObligationResume is the RunnerCapabilitiesHeader token for the
// required-review retention of ADR-140 (#5047) D9: this runner understands
// held_commit_review_obligation and retains it across a resume. A runner that
// omits it is served no held-commit field at all for a non-empty obligation, so
// its retry is one ordinary agent pass.
//
// WIRE VALUE: byte-identical to the backend's capabilityReviewObligationResume
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every required
// obligation is declined and the agent re-runs.
const CapabilityReviewObligationResume = "review-obligation-resume"

// CapabilityMergeCandidateTrainVerify is the RunnerCapabilitiesHeader token for
// the ADR-150 D3 train candidate pass (#5647): this runner understands the
// merge_candidate_verify_candidate_id / _diff_base_sha prompt fields, ensures
// the diff base is present and a proper ancestor of the candidate tip, injects
// FISHHAWK_DIFF_BASE into the committed-tree gate, and ships both anchors on
// every report of the pass. A runner that omits it is REFUSED a train pass
// (409 capability_absent) and the candidate is never re-triggered. ShipPullRequest
// also sends the header, so the backend records the advertisement as the
// SELF-ASSERTED runner_train_capability observation, not proof.
//
// WIRE VALUE: byte-identical to the backend's capabilityMergeCandidateTrainVerify
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every train pass
// is refused and ADR-150 D1 clamps the base to depth 1.
const CapabilityMergeCandidateTrainVerify = "merge-candidate-train-verify"

// CapabilityStageEnvironment is the RunnerCapabilitiesHeader token for ADR-115's
// per-stage acceptance environment (#4019): this runner decodes
// acceptance_stage_environment, allocates a host-local port block and rebinds
// the declared target to it. The backend REFUSES an opted-in acceptance stage's
// prompt (409 stage_environment_capability_missing) to a runner that omits it,
// so a stale runner fails closed rather than provisioning at the declared fixed
// port without the preview-target slot.
//
// WIRE VALUE: byte-identical to the backend's capabilityStageEnvironment
// (backend/internal/server/prompt.go). A drift is fail-SAFE: every opted-in
// acceptance prompt is refused.
const CapabilityStageEnvironment = "stage-environment"

// CapabilitySpecProvisioner is the RunnerCapabilitiesHeader token for ADR-160
// D7 (#5990): this runner decodes acceptance_provision and executes the
// spec-declared target.provision argv. Unlike every other token it is NOT in
// the static runnerCapabilities list: it is advertised only when the client's
// SpecProvisioners supply switch (FISHHAWK_RUNNER_SPEC_PROVISIONERS=1, D3) is
// on. The backend REFUSES a target.provision acceptance stage's prompt (409
// spec_provisioner_capability_missing) to a runner that omits it.
//
// WIRE VALUE: byte-identical to the backend's capabilitySpecProvisioner
// (backend/internal/server/acceptance_provision.go). A drift is fail-SAFE:
// every target.provision acceptance prompt is refused.
const CapabilitySpecProvisioner = "spec-provisioner"

// runnerCapabilities is the full static token list FetchPrompt (and, since
// #5647, ShipPullRequest) advertises. APPEND-ONLY: a new token goes at the end,
// so the combined header value the tests pin only ever grows.
var runnerCapabilities = []string{CapabilityPushResume, CapabilityMergeCandidateVerify, CapabilityChildPushResume, CapabilityReverifyResume, CapabilityReviewObligationResume, CapabilityMergeCandidateTrainVerify, CapabilityStageEnvironment}

// RunnerCapabilitiesValue is the RunnerCapabilitiesHeader value this binary
// sends. Exported so the backend-facing tests and the runner's own seam tests
// assert one derivation rather than a re-spelled literal.
func RunnerCapabilitiesValue() string { return strings.Join(runnerCapabilities, ",") }

// capabilitiesValue is the RunnerCapabilitiesHeader value THIS client sends:
// the static RunnerCapabilitiesValue(), plus CapabilitySpecProvisioner only
// when the SpecProvisioners supply switch is on (ADR-160 D3).
func (c *Client) capabilitiesValue() string {
	if c.SpecProvisioners {
		return RunnerCapabilitiesValue() + "," + CapabilitySpecProvisioner
	}
	return RunnerCapabilitiesValue()
}

// maxReachabilityHeaderBytes caps the serialized reachability header ShipPlan
// will attach (#2056). The advisory MUST NEVER break the plan upload: a
// pathologically large violation list that would overflow the server's header
// limit and fail the whole request is dropped here instead, so the plan still
// ships without its advisory. 16 KiB is ample for a real decomposition's
// per-phase counts + violations while staying well under the server's header
// budget.
const maxReachabilityHeaderBytes = 16 * 1024

// ShipPlanArgs collects everything ShipPlan needs.
type ShipPlanArgs struct {
	RunID   string
	StageID string
	// Plan is the JSON bytes of the standard_v1 plan artifact.
	// Caller is responsible for reading the file from --plan-out
	// and validating it locally before shipping.
	Plan       []byte
	PrivateKey ed25519.PrivateKey

	// Reachability is the optional symbol-reachability sweep result (#2056,
	// E50.4) the runner computed against the plan's split_proposal. When
	// non-nil ShipPlan serializes it to compact JSON and sends it in the
	// ReachabilityHeader header — an ADVISORY side channel that never touches
	// the signed plan body. nil (the common case: a plan with no
	// split_proposal, or a fail-open Analyze skip) sends no header.
	//
	// CROSS-MODULE WIRE CONTRACT: reachability.Result's json tags are the
	// runner→server wire contract; the backend owns a mirroring decode struct
	// (backend/internal/server.PlanReachabilityPayload) it cannot import across
	// the module boundary, so a tag drift silently fails the advisory open.
	// Locked by the exact-wire-key serialization test in upload_test.go.
	Reachability *reachability.Result

	// SeedSHA is the plan seed (#4436): the commit the plan agent's working
	// tree sat at when the agent started. Non-empty sends it in PlanSeedHeader;
	// empty (an unresolvable HEAD) sends no header, and the backend then runs
	// the plan review diff-only. NOT covered by the body signature, like
	// Reachability.
	SeedSHA string
	// StageExecution is the attempt the plan belongs to, from the prompt
	// response. 0 sends no StageExecutionHeader.
	StageExecution int
}

// reachabilityHeaderValue serializes args.Reachability to the compact JSON the
// ReachabilityHeader carries, or "" when there is nothing to send (nil result
// or a marshal failure). It is FAIL-OPEN by construction: it never lets the
// advisory break the plan upload.
//
// When the full result exceeds maxReachabilityHeaderBytes it is NOT discarded
// wholesale (#2056 fixup). Dropping a VALID sweep whose violation list is large
// enough to overflow the header budget would deny the operator the per-phase
// counts AND every named cross-boundary violation for exactly the leaky
// partitions the advisory exists to surface. Instead a REDUCED payload ships:
// the per-phase counts (bounded by phase count) plus the largest prefix of
// violations that still fits under the cap. The per-phase DerivedCount already
// reflects the FULL leak, so the counts stay accurate even when the
// named-violation list is trimmed. Only a pathological payload that overflows
// even with zero violations falls back to "" (header-less, upload proceeds).
func reachabilityHeaderValue(res *reachability.Result) string {
	if res == nil {
		return ""
	}
	b, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	if len(b) <= maxReachabilityHeaderBytes {
		return string(b)
	}

	// Oversized: keep the phases and binary-search the largest violation prefix
	// that still fits. Re-slicing res.Violations never mutates the caller's
	// slice contents, and `reduced` is a shallow struct copy so the search
	// leaves the original Result untouched.
	reduced := *res
	lo, hi := 0, len(res.Violations)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		reduced.Violations = res.Violations[:mid]
		rb, rerr := json.Marshal(&reduced)
		if rerr == nil && len(rb) <= maxReachabilityHeaderBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	reduced.Violations = res.Violations[:lo]
	rb, rerr := json.Marshal(&reduced)
	if rerr != nil || len(rb) > maxReachabilityHeaderBytes {
		// Even the phases-only payload overflows — fail open, header-less.
		return ""
	}
	return string(rb)
}

// ShipPlanResult is the (run, stage, content_hash, idempotent) tuple
// the backend echoes on 201 / 200. Idempotent=true means a plan
// with this content_hash already existed for this stage; the backend
// returned it unchanged and didn't insert a duplicate row.
type ShipPlanResult struct {
	ID            string `json:"id"`
	StageID       string `json:"stage_id"`
	ContentHash   string `json:"content_hash"`
	SchemaVersion string `json:"schema_version"`
	Idempotent    bool   `json:"idempotent"`
}

// ShipPlan signs the plan bytes and POSTs them to
// /v0/runs/{run_id}/plan?stage_id=…. Retries transient failures
// (5xx, network errors). Permanent failures bubble up:
//
//   - 400 plan_invalid → ErrPlanInvalid (agent produced a non-schema plan)
//   - 401 signature_*  → ErrSignatureRejected
//   - 404 stage/key    → ErrNotFound
//
// On 201 the backend created a fresh artifact; on 200 the upload
// matched an existing one (Result.Idempotent==true).
func (c *Client) ShipPlan(ctx context.Context, args ShipPlanArgs) (*ShipPlanResult, error) {
	if len(args.Plan) == 0 {
		return nil, errors.New("upload: empty plan")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	digest := sha256.Sum256(args.Plan)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	// Serialize the advisory reachability sweep once (fail-open: "" when there
	// is nothing to send or the payload is oversized). It rides in a header, not
	// the signed body, so it is not covered by sigHex — the server treats it as
	// advisory and never authenticates it.
	reachHeader := reachabilityHeaderValue(args.Reachability)

	endpoint := fmt.Sprintf("%s/v0/runs/%s/plan?stage_id=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
	)

	// TERMINAL EGRESS (E68.7 / #2897): the plan artifact is the plan stage's
	// SETTLING upload — without it the stage has produced nothing the gate can
	// read — so it shares the terminal budget and the same phase deadline as
	// ShipTrace and ReportRunnerFailure.
	maxRetries, backoff, backoffCap := c.terminalRetryPolicy()
	ctx, cancel := c.settlingEgressContext(ctx)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(args.Plan))
		if err != nil {
			return nil, fmt.Errorf("upload: build plan request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		req.Header.Set("Accept", "application/json")
		if reachHeader != "" {
			req.Header.Set(ReachabilityHeader, reachHeader)
		}
		if args.SeedSHA != "" {
			req.Header.Set(PlanSeedHeader, args.SeedSHA)
		}
		if args.StageExecution > 0 {
			req.Header.Set(StageExecutionHeader, strconv.Itoa(args.StageExecution))
		}
		req.ContentLength = int64(len(args.Plan))

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: ship plan: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
			var out ShipPlanResult
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("upload: decode plan response: %w", err)
			}
			// The plan landed: close the phase so a ShipTrace later in the
			// same stage opens a fresh one (see endTerminalEgressPhase).
			c.endTerminalEgressPhase()
			return &out, nil
		case resp.StatusCode == http.StatusBadRequest:
			brief, full := readClassifiableBody(resp)
			_ = resp.Body.Close()
			// 400s are permanent; the body's error CODE distinguishes an
			// agent-output-invalid rejection (ErrPlanInvalid → runner
			// category-B) from everything else (validation_failed on a
			// path/query issue and friends → category-C).
			if isAgentOutputInvalid(full) {
				return nil, fmt.Errorf("%w: %s", ErrPlanInvalid, brief)
			}
			return nil, fmt.Errorf("upload: ship plan: 400: %s", brief)
		case resp.StatusCode == http.StatusUnauthorized:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusConflict:
			// Permanent: the same bytes for the same attempt get the same answer.
			err := conflictError("ship plan", resp)
			_ = resp.Body.Close()
			return nil, err
		case resp.StatusCode >= 500:
			lastErr = statusError("ship plan", resp)
			_ = resp.Body.Close()
			continue
		default:
			lastErr = statusError("ship plan", resp)
			_ = resp.Body.Close()
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("upload: ship plan exhausted retries: %w", lastErr)
}

// ShipAcceptanceArgs collects everything ShipAcceptance needs.
type ShipAcceptanceArgs struct {
	RunID   string
	StageID string
	// Body is the JSON bytes of the acceptance verdict (the ADR-049
	// evidence shape). The runner validates + redacts it locally
	// before shipping; the bytes shipped here are the bytes the
	// backend verifies the signature against and stores verbatim.
	Body       []byte
	PrivateKey ed25519.PrivateKey
}

// ShipAcceptanceResult is the (id, stage, content_hash, verdict,
// idempotent) tuple the backend echoes on 201 / 200. Idempotent=true
// means an acceptance record with this content_hash already existed
// for this stage; the backend returned it unchanged.
type ShipAcceptanceResult struct {
	ID          string `json:"id"`
	StageID     string `json:"stage_id"`
	ContentHash string `json:"content_hash"`
	Verdict     string `json:"verdict"`
	FailureMode string `json:"failure_mode,omitempty"`
	Idempotent  bool   `json:"idempotent"`
}

// ShipAcceptance signs the verdict bytes and POSTs them to
// /v0/runs/{run_id}/acceptance?stage_id=… (E31.7 / #1535). Modeled on
// ShipPlan: retries transient failures (5xx, network errors) on the
// TERMINAL-EGRESS budget and shared phase deadline (#2897, moved here by
// #4077 — the verdict is the acceptance stage's SETTLING upload, so a
// fishhawkd restart mid-upload must be ridden out, not lost on the ~3.5s blip
// budget). Permanent failures bubble up after ONE attempt:
//
//   - 400 acceptance_invalid → ErrAcceptanceInvalid (bad verdict shape;
//     category-B at the call site)
//   - 401 signature_*        → ErrSignatureRejected
//   - 404 stage/key          → ErrNotFound
//   - 413 body_too_large     → *AcceptanceBodyTooLargeError (matches
//     ErrAcceptanceBodyTooLarge; carries details.limit_bytes — the ship
//     site re-bounds once to it, E72.11 / #3447)
//
// On 201 the backend created a fresh artifact; on 200 the upload
// matched an existing one (Result.Idempotent==true).
func (c *Client) ShipAcceptance(ctx context.Context, args ShipAcceptanceArgs) (*ShipAcceptanceResult, error) {
	if len(args.Body) == 0 {
		return nil, errors.New("upload: empty acceptance body")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	digest := sha256.Sum256(args.Body)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/runs/%s/acceptance?stage_id=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
	)

	// TERMINAL EGRESS (E68.7 / #2897, #4077): the verdict is the acceptance
	// stage's SETTLING upload — without it the agent's settled outcome never
	// reaches the backend — so it shares the terminal budget and the same phase
	// deadline as ShipTrace, ShipPlan and ReportRunnerFailure. A failure here is
	// followed promptly by the last-word report, which joins this phase.
	maxRetries, backoff, backoffCap := c.terminalRetryPolicy()
	ctx, cancel := c.settlingEgressContext(ctx)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(args.Body))
		if err != nil {
			return nil, fmt.Errorf("upload: build acceptance request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		req.Header.Set("Accept", "application/json")
		req.ContentLength = int64(len(args.Body))

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: ship acceptance: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
			var out ShipAcceptanceResult
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("upload: decode acceptance response: %w", err)
			}
			// The verdict landed: close the phase so a ShipTrace later in the
			// same stage opens a fresh one (see endTerminalEgressPhase).
			c.endTerminalEgressPhase()
			return &out, nil
		case resp.StatusCode == http.StatusBadRequest:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			// 400s are permanent; the body distinguishes acceptance_invalid
			// (bad verdict shape) from validation_failed (path/query issues).
			if strings.Contains(detail, "acceptance_invalid") {
				return nil, fmt.Errorf("%w: %s", ErrAcceptanceInvalid, detail)
			}
			return nil, fmt.Errorf("upload: ship acceptance: 400: %s", detail)
		case resp.StatusCode == http.StatusUnauthorized:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusRequestEntityTooLarge:
			// 413 body_too_large (E72.11 / #3447): permanent for these bytes,
			// never retried. Typed so the ship site can re-bound ONCE to the
			// backend-declared limit; limit_bytes is 0 when absent.
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, &AcceptanceBodyTooLargeError{LimitBytes: parseErrorLimitBytes(detail), Detail: detail}
		case resp.StatusCode >= 500:
			lastErr = statusError("ship acceptance", resp)
			_ = resp.Body.Close()
			continue
		default:
			lastErr = statusError("ship acceptance", resp)
			_ = resp.Body.Close()
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("upload: ship acceptance exhausted retries: %w", lastErr)
}

// ShipPullRequestArgs collects everything ShipPullRequest needs.
// Body is the JSON-encoded artifact (the runner serializes the
// PullRequestPayload before signing so the bytes the backend
// verifies against are the same bytes it stores).
type ShipPullRequestArgs struct {
	RunID      string
	StageID    string
	Body       []byte
	PrivateKey ed25519.PrivateKey

	// Outcome, when set to "failed", turns this into a failure-report POST
	// (#742): instead of the success PR artifact in Body, ShipPullRequest
	// signs and ships {"outcome":"failed","category":...,"reason":...} so
	// the backend fails the implement stage its trace gate left in
	// `running`. Category is "B" (invalid PR shape / compile-gate) or "C"
	// (network/git/GitHub).
	//
	// When Outcome is "pushed", this is a decomposed-child push-success
	// report (#771): no PR was opened, so instead of the success PR artifact
	// in Body, ShipPullRequest signs and ships
	// {"outcome":"pushed","branch":...,"head_sha":...,"base_sha":...,
	// "files_changed_count":...} so the backend drives the child stage's
	// terminal transition its push_to_shared_branch trace gate left in
	// `running`. Branch/HeadSHA/BaseSHA carry the pushed shared-branch commit.
	//
	// When Outcome is "fixup_pushed", this is a fix-up re-dispatch
	// push-success report (#794): no PR was opened (the fix-up commit landed on
	// the EXISTING PR branch), so instead of the success PR artifact in Body,
	// ShipPullRequest signs and ships
	// {"outcome":"fixup_pushed","branch":...,"head_sha":...,"base_sha":...,
	// "files_changed_count":...} so the backend drives the fix-up stage's
	// terminal transition its push_fixup trace gate left in `running`.
	//
	// When Outcome is "fixup_no_changes", this is a fix-up re-dispatch that
	// produced NO changes (#856): the fix-up pass committed nothing, so no new
	// commit landed on the PR branch, but the push_fixup trace gate still left
	// the fix-up stage in `running`. ShipPullRequest signs and ships
	// {"outcome":"fixup_no_changes","branch":...,"base_sha":...,
	// "files_changed_count":0} (no head_sha — the branch tip is unchanged) so
	// the backend drives the fix-up stage's terminal transition and re-parks the
	// review gate, instead of hanging until the SLA watchdog reaps it.
	//
	// When Outcome is "scope_park", this is a missing-declared-scope-file-ONLY
	// park report (#1231): the implement stage's sole committed-tree gate failure
	// was the #1151 scope-completeness shortfall, so the runner pushed the
	// gate-verified commit to the run branch WITHOUT opening a PR. ShipPullRequest
	// signs and ships
	// {"outcome":"scope_park","branch":...,"head_sha":...,"base_sha":...,
	// "verified_tree_sha":...,"missing_paths":[...]} so the backend records the
	// park payload, transitions the implement stage to awaiting_scope_decision (a
	// parked judgment, NOT a category-B failure), and surfaces an in-band operator
	// exempt/fail decision — instead of the trace gate leaving the stage hung in
	// `running` until the SLA watchdog reaps it. TreeSHA pins the gate-verified
	// tree (wire tag verified_tree_sha); MissingPaths names the declared paths the
	// commit did not touch. The outcome string + tags are byte-identical to the
	// backend's scope_park pullRequestBody decode (slice 1).
	//
	// When Outcome is "conflict_resolution_pushed", this is the TERMINAL success
	// report of a bounded conflict-resolution pass (#3202): the runner merged
	// the advanced base locally, gated the agent's edits to the conflicted
	// hunks, committed the single merge commit and PUSHED it to the run branch
	// itself. No PR was opened (the PR already exists and tracks this branch).
	// ShipPullRequest signs and ships
	// {"outcome":"conflict_resolution_pushed","branch":...,"head_sha":...,
	// "base_sha":...,"files_changed_count":...} so the backend drives the
	// stage's terminal transition instead of leaving it in `running`.
	//
	// When Outcome is empty the success Body path (a real PR artifact) is
	// used unchanged.
	Outcome  string
	Category string
	Reason   string

	// Branch, HeadSHA, BaseSHA, and FilesChangedCount carry the pushed
	// commit details for the Outcome=="pushed" child-push (#771) and
	// Outcome=="fixup_pushed" fix-up (#794) reports. Unused for the empty
	// (success Body) path.
	//
	// On the Outcome=="failed" path, Branch/HeadSHA/BaseSHA (plus TreeSHA below,
	// shipped as verified_tree_sha) are the OPTIONAL PR-open checkpoint (#2169):
	// they are populated only when the failure happened AFTER CommitAndPush
	// pushed the gate-verified commit, and are all empty on a pre-push failure —
	// which keeps that body byte-identical to the pre-#2169 failure shape.
	Branch            string
	HeadSHA           string
	BaseSHA           string
	FilesChangedCount int

	// TreeSHA and MissingPaths carry the scope-completeness park payload for the
	// Outcome=="scope_completeness_parked" report (#1231). TreeSHA is the
	// gate-verified tree object hash of the held commit; MissingPaths is the
	// order-preserving list of concrete declared scope.files the commit did not
	// touch. Unused (and dropped via omitempty below) for every other outcome.
	TreeSHA      string
	MissingPaths []string

	// UnsatisfiedAssertions carries the SECOND scope_park shortfall class
	// (#2501): the operator-declared binding assertions the held commit did not
	// satisfy. Exactly one of MissingPaths / UnsatisfiedAssertions is populated
	// on a park report (a compound failure never parks — it keeps the category-B
	// abort). Dropped via omitempty below, so a pure missing-scope park's signed
	// bytes stay byte-identical to the pre-#2501 body.
	UnsatisfiedAssertions []BindingAssertionReport

	// BuildRequiredPaths carries the THIRD scope_park shortfall class (#2548):
	// the scope-EXCLUDED paths a DECOMPOSED CHILD's committed tree needed to
	// build, i.e. the files a sibling slice owns that the decomposition boundary
	// cut away. Populated only on a decomposed child's build-required park;
	// omitted (omitempty on the wire) everywhere else, so every existing SIGNED
	// body stays byte-identical.
	BuildRequiredPaths []string

	// ApplyPath carries the near-deterministic fix-up apply provenance (#1165)
	// for the Outcome=="fixup_pushed" report: "applied" (a clean git-apply of
	// every routed concern's suggested_patch, no agent), "agent" (no apply-list
	// served / fell back to the agent), "apply_failed_fellback" (an apply-list
	// was served, the apply or its verify gate failed, the worktree reset
	// cleanly, and the agent re-derived), or "apply_failed_reset_failed". Only
	// the fixup_pushed report populates it; with the json omitempty tag below the
	// "pushed" child-push and "fixup_no_changes" bodies stay byte-identical.
	ApplyPath string

	// PRTitle and PRBody carry the agent-authored pull-request text onto the
	// Outcome=="scope_park" park report and the checkpoint-bearing
	// Outcome=="failed" report (#2570), so a held-commit RESUME opens a real pull
	// request instead of the `chore: fishhawk implement stage <id>` placeholder.
	// PRBody excludes the Fishhawk attribution footer — the OPENING runner owns
	// it (see HeldCommitPRText). Both are clamped and budgeted against the
	// backend's 32 KiB request cap before shipping; empty on every other outcome
	// and on every pre-push failure, where the body stays byte-identical to today.
	// The decomposed child's Outcome=="pushed" report (#5192) also carries
	// PRBody (never PRTitle), bounded by fitChildPushPRBody, so the parent's
	// consolidated PR can splice the slice's `## Test plan` / `## Notes`.
	// With ADR-174, ChildPR.Body is the supported input instead. The
	// other push-shaped outcomes ignore it.
	// ResumeKind is the CHECKPOINT DISCRIMINATOR on an Outcome=="failed" report
	// (E45.86 / #3621). Empty — the legacy value — means the PR-OPEN checkpoint
	// (#2169) or no checkpoint at all, and the marshalled body is then
	// BYTE-IDENTICAL to every pre-#3621 failure report. "push" means the
	// gate-verified commit exists LOCALLY but was never published, so the
	// backend records it under its OWN audit category rather than as a pr_open
	// checkpoint. "push_discarded" means a preserved push-kind checkpoint was
	// permanently refused at consume time and its verified tree is being thrown
	// away, so the backend audits the discard and records NO checkpoint.
	// "reverify" (#4190) means a standalone open-PR stage's committed-tree verify
	// failed category C after a successful agent pass and its last verify_run
	// head is pinned locally: HeadSHA is that pinned commit, BaseSHA its parent,
	// and VerifiedTreeSHA is EMPTY (nothing certified the tree). The backend
	// records it under its own verify_resume_checkpoint category, and only when
	// the report newly fails the stage category C.
	ResumeKind string

	PRTitle string
	PRBody  string

	// PendingAmendmentIDs, CheckpointRef and CheckpointSHA carry the
	// OutcomeAmendmentPark report (#5412): the scope-amendment ids the runner
	// saw pending at agent-phase end (the backend re-derives the parked set from
	// its own rows and records these only as reported_amendment_ids), and the
	// fail-open checkpoint ref and commit the parked working tree was pinned at
	// (both empty when the pin failed). Unused on every other outcome.
	PendingAmendmentIDs []string
	CheckpointRef       string
	CheckpointSHA       string

	// ReviewObligation is the required supplemental review this report's
	// checkpoint or park retains (ADR-140 (#5047) D9). Nil keeps the legacy bytes.
	ReviewObligation *ReviewObligation

	// ScenarioIDs and RetiredScenarios carry the acceptance scenario-corpus
	// report payloads (E72.4 / #3328): on OutcomeAcceptanceScenariosPushed the
	// persisted scenario ids and the FULL served retirements merged into
	// retired.yaml (Branch/HeadSHA/BaseSHA carry the commit); on
	// OutcomeAcceptanceScenarioRetirementDropped the dropped entries, with
	// Reason naming the exit path. Unused on every other outcome.
	ScenarioIDs      []string
	RetiredScenarios []scenario.RetiredEntry

	// PersistOutcome and PushAttempted carry the
	// OutcomeAcceptanceScenariosNotPushed report (#5307): the non-push persist
	// outcome (persist_skipped | persist_refused | persist_failed) and whether
	// gitops.PushCommittedBranch was invoked and errored, so the push may have
	// landed. Reason carries the redacted, bounded persist reason and Branch
	// the run branch. Unused on every other outcome.
	PersistOutcome string
	PushAttempted  bool

	// MergeCandidateResult, MergeCandidateReason and MergeCandidateOutputTail
	// carry the OutcomeMergeCandidateVerified report (ADR-090 D3 / #4018):
	// the result (passed | failed | not_executed), why a pass did not reach a
	// verdict, and the verify output's tail. The caller REDACTS the tail
	// before handing it here; ShipPullRequest only bounds it. Branch and
	// HeadSHA carry the verified run-branch tip. Unused on every other outcome.
	MergeCandidateResult     string
	MergeCandidateReason     string
	MergeCandidateOutputTail string
	// MergeCandidateFailures is the failure-signal excerpt of a non-passed
	// pass (#4250), selected from the whole redacted output so it can
	// include early failures absent from the tail. A saved path leads the
	// excerpt and takes priority when budgeting the marshalled report.
	// MergeCandidateFailureSummary is the parsed failing package / test /
	// build-failed names over the same whole output (#4250 approval condition
	// C2), so a consumer never re-parses the excerpt and the names survive its
	// budget. Both are empty on a passed pass and omitted from the body when
	// empty, so a passing report stays decodable by an older fishhawkd.
	MergeCandidateFailures       string
	MergeCandidateFailureSummary *MergeCandidateFailureSummary
	// MergeCandidateCandidateID and MergeCandidateDiffBaseSHA are the train
	// anchors (ADR-150 D3, #5647) the pass was served, shipped on EVERY report
	// of a train pass (passed, failed, not_executed) so the backend binds the
	// verdict to that candidate and diff base. Empty on a depth-1 pass, where
	// the body stays byte-identical.
	MergeCandidateCandidateID string
	MergeCandidateDiffBaseSHA string

	// PatchCoverageOutcome is the nonce-attested patch-coverage outcome
	// (#5825, ADR-157 D2(b)): passed | not_applicable | skipped | failed. It
	// rides ONLY the Outcome=="fixup_pushed" report and the
	// OutcomeMergeCandidateVerified report; every other outcome drops it. The
	// caller sets it only when the served prompt advertised
	// FetchedPrompt.SupportsPatchCoverageOutcome, and an empty value keeps
	// both bodies byte-identical to today. (The success PR artifact carries
	// the same key in the caller-built Body map instead.)
	PatchCoverageOutcome string

	// ResolvedPaths .. ResolutionPatchUnavailableDetail carry the OPTIONAL
	// resolution summary of an Outcome=="conflict_resolution_pushed" report
	// (#4795): the sorted conflicted paths the pass resolved (with a truncated
	// flag), the `git show --remerge-diff` patch of the merge commit (with a
	// truncated flag), or a reason and detail naming why no patch ships. The
	// runner populates them only when the served prompt advertised
	// FetchedPrompt.ConflictResolutionSummary; empty everywhere else, where the
	// body stays byte-identical. ShipPullRequest budgets them against
	// MaxPullRequestReportBytes (shrinkConflictResolutionSummary). Unused on
	// every other outcome.
	ResolvedPaths                    []string
	ResolvedPathsTruncated           bool
	ResolutionPatch                  string
	ResolutionPatchTruncated         bool
	ResolutionPatchUnavailableReason string
	ResolutionPatchUnavailableDetail string
	// ChildPR is supplied only for a child push or its push checkpoint.
	// PRBody remains the legacy input for a peer without support.
	ChildPR *ChildPRDelivery
}

// ResolutionPatchExceedsReportCap is the resolution_patch_unavailable_reason a
// conflict_resolution_pushed report carries when the remerge-diff patch was
// dropped to fit MaxPullRequestReportBytes (#4795). It MIRRORS the backend's
// closed slug of the same text (backend/internal/prompt).
const ResolutionPatchExceedsReportCap = "resolution_patch_exceeds_report_cap"

// MergeCandidateFailureSummary is the structured failing-name summary of a
// non-passed merge-candidate pass (#4250 approval condition C2): the failing
// package import paths, the `--- FAIL:` test names and the packages whose FAIL
// line carried `[build failed]`/`[setup failed]`, each deduplicated in order
// of appearance and capped (10 entries, 200 bytes each), with Lossy set when
// any cap dropped or cut an entry. The names are runner-parsed from REDACTED,
// UNTRUSTED verify output.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's mergeCandidateFailureSummary (backend/internal/server/pullrequest.go);
// the merge_candidate_failure_summary pair in backend/internal/wirecontract
// pins them.
type MergeCandidateFailureSummary struct {
	Packages    []string `json:"packages,omitempty"`
	Tests       []string `json:"tests,omitempty"`
	BuildFailed []string `json:"build_failed,omitempty"`
	Lossy       bool     `json:"lossy"`
}

// OutcomeMergeCandidateVerified is the report outcome of a verify-only
// merge-candidate pass (ADR-090 D3). It MIRRORS the backend's pullRequestBody
// outcome literal (backend/internal/server/pullrequest.go).
const OutcomeMergeCandidateVerified = "merge_candidate_verified"

// MaxMergeCandidateOutputTailBytes bounds the shipped verify-output tail. It
// MIRRORS the backend's mergeCandidateOutputTailMax
// (backend/internal/server/merge_candidate_verify.go), which re-bounds it
// server-side; keeping the runner's bound equal means the stored tail is
// exactly what was shipped. MaxMergeCandidateReasonBytes bounds the reason.
// MaxMergeCandidateFailuresBytes bounds the failure-signal excerpt (#4250) and
// MIRRORS the backend's mergeCandidateFailuresMax the same way. These are RAW
// bounds: JSON escaping can expand a field up to six-fold, so ShipPullRequest
// also budgets the MARSHALLED body against MaxPullRequestReportBytes
// (shrinkMergeCandidateBodyFields).
const (
	MaxMergeCandidateOutputTailBytes = 4096
	MaxMergeCandidateReasonBytes     = 1024
	MaxMergeCandidateFailuresBytes   = 8192
)

// pullRequestMergeCandidateBody is the wire shape for
// Outcome=="merge_candidate_verified" (ADR-090 D3): the verified head plus the
// result. No base_sha and no PR fields — the pass pushed nothing.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's pullRequestBody (backend/internal/server/pullrequest.go); the
// ship_merge_candidate pair in backend/internal/wirecontract pins them.
type pullRequestMergeCandidateBody struct {
	Outcome                  string `json:"outcome"`
	Branch                   string `json:"branch"`
	HeadSHA                  string `json:"head_sha"`
	MergeCandidateResult     string `json:"merge_candidate_result"`
	MergeCandidateReason     string `json:"merge_candidate_reason,omitempty"`
	MergeCandidateOutputTail string `json:"merge_candidate_output_tail,omitempty"`
	// MergeCandidateFailures / MergeCandidateFailureSummary (#4250) are
	// omitempty: a passed pass ships neither, so its body stays byte-identical
	// and decodes on a fishhawkd that predates them.
	MergeCandidateFailures       string                        `json:"merge_candidate_failures,omitempty"`
	MergeCandidateFailureSummary *MergeCandidateFailureSummary `json:"merge_candidate_failure_summary,omitempty"`
	// MergeCandidateCandidateID / MergeCandidateDiffBaseSHA are the train
	// anchors (ADR-150 D3, #5647): omitempty, so a depth-1 body is
	// byte-identical. shrinkMergeCandidateBodyFields never cuts them.
	MergeCandidateCandidateID string `json:"merge_candidate_candidate_id,omitempty"`
	MergeCandidateDiffBaseSHA string `json:"merge_candidate_diff_base_sha,omitempty"`
	// PatchCoverageOutcome (#5825) is the pass's nonce-attested
	// patch-coverage outcome, sent only to a backend that advertised
	// supports_patch_coverage_outcome. omitempty keeps every other body
	// byte-identical; shrinkMergeCandidateBodyFields never cuts it.
	PatchCoverageOutcome string `json:"patch_coverage_outcome,omitempty"`
}

// boundMergeCandidateTail keeps the LAST max bytes of s (the end of verify
// output names the failure), re-validated as UTF-8 after the cut.
func boundMergeCandidateTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[len(s)-max:], "")
}

// boundMergeCandidateFailures keeps the FIRST max bytes of s — the excerpt
// lists the earliest failures first — re-validated as UTF-8 after the cut.
func boundMergeCandidateFailures(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}

// A formatting hint only. Output can imitate a saved path. Never open it.
var savedVerifyPathRE = regexp.MustCompile(`^/(.*/)?verify-v1-[0-9A-Fa-f]{32}\.log$`)

// shrinkMergeCandidateBodyFields measures the marshalled report after each
// cut. Keep the earliest failures, then the end of the tail, then drop tests,
// build_failed and packages on a lossy summary copy, then trim the reason's
// end. A saved path on line one (up to 512 bytes) and a complete truncation
// note take priority over all of those. Sacrifice the note, LF and finally
// path bytes only after exhausting the ordinary cuts. Never cut the verdict,
// train anchors or patch coverage. Return false if even that envelope is too big.
func shrinkMergeCandidateBodyFields(body *pullRequestMergeCandidateBody, maxBytes int) bool {
	fits := func() bool {
		over, ok := marshalOverflow(body, maxBytes)
		return ok && over <= 0
	}
	if fits() {
		return true
	}
	failures := &body.MergeCandidateFailures
	first, excerpt, hasLF := strings.Cut(*failures, "\n")
	protected := len(first) <= 512 && savedVerifyPathRE.MatchString(first)
	if !protected {
		if shrinkMergeCandidateText(failures, boundMergeCandidateFailures, fits) {
			return true
		}
	} else if excerpt != "" {
		prefix := first + "\n[failures truncated]"
		*failures = excerpt
		cut := func(s string, n int) string {
			head := boundMergeCandidateFailures(s, n)
			if head == "" {
				return prefix
			}
			return prefix + "\n" + head
		}
		if shrinkMergeCandidateText(failures, cut, func() bool {
			return len(*failures) <= MaxMergeCandidateFailuresBytes && fits()
		}) {
			return true
		}
	}
	if shrinkMergeCandidateText(&body.MergeCandidateOutputTail, boundMergeCandidateTail, fits) {
		return true
	}
	if s := body.MergeCandidateFailureSummary; s != nil {
		summary := *s
		body.MergeCandidateFailureSummary = &summary
		for _, list := range []*[]string{&summary.Tests, &summary.BuildFailed, &summary.Packages} {
			if len(*list) == 0 {
				continue
			}
			*list = nil
			summary.Lossy = true
			if fits() {
				return true
			}
		}
	}
	if shrinkMergeCandidateText(&body.MergeCandidateReason, boundMergeCandidateFailures, fits) {
		return true
	}
	if protected {
		*failures = first
		if hasLF {
			*failures += "\n"
		}
		return fits() || shrinkMergeCandidateText(failures, boundMergeCandidateFailures, fits)
	}
	return fits()
}

// shrinkMergeCandidateText cuts *field to the LARGEST length n for which
// fits() holds with *field = cut(original, n), found by binary search (the
// marshalled size is non-decreasing in n, and escape expansion is too
// non-uniform to predict from raw lengths). It reports whether the body now
// fits. If even cut(original, 0) is too large, leave that minimum (possibly
// a fixed prefix) in place and move to the next rung.
func shrinkMergeCandidateText(field *string, cut func(string, int) string, fits func() bool) bool {
	original := *field
	*field = cut(original, 0)
	if original == "" || !fits() {
		return false
	}
	lo, hi := 0, len(original) // fits at lo, does not fit at hi
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		*field = cut(original, mid)
		if fits() {
			lo = mid
		} else {
			hi = mid
		}
	}
	*field = cut(original, lo)
	return true
}

// pullRequestFailureBody is the failure-report wire shape ShipPullRequest
// marshals when Args.Outcome == "failed". Mirrors the optional fields the
// backend's pullRequestBody decodes (#742); kept here so the runner owns
// the bytes it signs.
type pullRequestFailureBody struct {
	Outcome  string `json:"outcome"`
	Category string `json:"category"`
	Reason   string `json:"reason"`

	// Branch, HeadSHA, BaseSHA, and VerifiedTreeSHA are the PR-OPEN CHECKPOINT
	// (#2169): the pushed coordinates of a failure that happened AFTER
	// CommitAndPush already landed the gate-verified commit on the run branch (a
	// PR-open failure, or a ship failure once the PR was open). The backend
	// records them into the pull_request_failed audit payload as push_checkpoint,
	// and the prompt-time resume gate then re-dispatches the stage to re-attempt
	// only the idempotent OpenPR from this exact head — no agent re-invocation.
	//
	// A push-kind checkpoint also carries these before a successful push
	// when the runner holds a recoverable local commit. Without a checkpoint
	// every field is omitted, preserving the original failure envelope.
	Branch          string `json:"branch,omitempty"`
	HeadSHA         string `json:"head_sha,omitempty"`
	BaseSHA         string `json:"base_sha,omitempty"`
	VerifiedTreeSHA string `json:"verified_tree_sha,omitempty"`

	// ResumeKind DISCRIMINATES the checkpoint the coordinates above encode
	// (E45.86 / #3621): "push" (committed locally, never published),
	// "push_discarded" (a preserved push checkpoint permanently refused),
	// "reverify" (#4190: a pinned verify-head commit whose committed-tree verify
	// failed category C, no verified tree), or — on every legacy path — ABSENT.
	// omitempty plus the runner never setting it outside the three new kinds is
	// what keeps the pre-push and pr_open bodies BYTE-IDENTICAL, so an old backend's DisallowUnknownFields decoder never
	// sees an unknown field and can never 400 a report the stage's recovery
	// depends on.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (resume_kind) MUST stay
	// byte-identical to the backend's pullRequestBody.ResumeKind
	// (backend/internal/server/pullrequest.go).
	ResumeKind string `json:"resume_kind,omitempty"`

	// HeldCommitPRText is the agent-authored PR title + body the checkpoint
	// carries (#2570), fully omitempty so every pre-#2570
	// failure body — and therefore every signature and content hash over it — is
	// BYTE-IDENTICAL. Populated only alongside a real checkpoint.
	HeldCommitPRText

	// ReviewObligation is the required review the checkpoint retains (ADR-140
	// (#5047) D9), omitempty so a report without one keeps its
	// bytes, signature and content hash. shrinkFailureBodyFields never touches it:
	// a truncated set would read as a smaller obligation. A report that cannot fit
	// it gives up the whole checkpoint instead (clearFailureCheckpoint).
	ReviewObligation *ReviewObligation `json:"review_obligation,omitempty"`

	// CROSS-MODULE WIRE CONTRACT: flat ADR-174 fields shared by ship_child_push
	// and ship_failure with the server pullRequestBody union.
	PRBodyStatus        string `json:"pr_body_status,omitempty"`
	PRBodyRawBytes      *int   `json:"pr_body_raw_bytes,omitempty"`
	PRBodyCopy          string `json:"pr_body_copy,omitempty"`
	PRBodyPriorStatus   string `json:"pr_body_prior_status,omitempty"`
	PRBodyPriorBytes    *int   `json:"pr_body_prior_bytes,omitempty"`
	PRBodyRunID         string `json:"pr_body_run_id,omitempty"`
	PRBodyStageID       string `json:"pr_body_stage_id,omitempty"`
	PRBodyReportAttempt string `json:"pr_body_report_attempt,omitempty"`
	PRBodyTraceAttempt  string `json:"pr_body_trace_attempt,omitempty"`
	PRBodyBundleSHA256  string `json:"pr_body_bundle_sha256,omitempty"`
	PRBodySHA256        string `json:"pr_body_sha256,omitempty"`
	PRBodyResumed       bool   `json:"pr_body_resumed,omitempty"`
}

// clearFailureCheckpoint empties every checkpoint coordinate, the resume kind and
// the obligation TOGETHER. A report that kept coordinates without its obligation
// would read as a resumable carrier that owes no review, so an unfittable required
// set costs the checkpoint and the retry is one full agent pass.
func clearFailureCheckpoint(body *pullRequestFailureBody) {
	body.Branch, body.HeadSHA, body.BaseSHA, body.VerifiedTreeSHA = "", "", "", ""
	body.ResumeKind = ""
	body.HeldCommitPRText = HeldCommitPRText{}
	body.ReviewObligation = nil
}

// AcceptanceCriterionEntry is one effective acceptance criterion the backend
// serves on an acceptance-stage prompt (E72.4 / #3328), the input to
// scenario.Compose: the plan text plus whether the criterion is drivable.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceCriterionEntry (backend/internal/server/prompt.go); the
// wirecontract manifest pins the pair ModeExact.
type AcceptanceCriterionEntry struct {
	ID            string   `json:"id"`
	Statement     string   `json:"statement"`
	VerifyHint    string   `json:"verify_hint,omitempty"`
	Preconditions []string `json:"preconditions,omitempty"`
	Drivable      bool     `json:"drivable"`
}

// Acceptance-stage scenario-corpus report outcomes (E72.4 / #3328), the
// Args.Outcome discriminators ShipPullRequest marshals for the acceptance
// runner's post-verdict scenario commit and for a served retirement the
// runner could not persist.
const (
	OutcomeAcceptanceScenariosPushed           = "acceptance_scenarios_pushed"
	OutcomeAcceptanceScenarioRetirementDropped = "acceptance_scenario_retirement_dropped"
	// OutcomeAcceptanceScenariosNotPushed (#5307) reports every NON-push exit
	// of the post-verdict persist step, so the backend records the outcome the
	// acceptance verdict hold waits for. It is NOT a push report: it writes no
	// reported-head row and isPushReportOutcome leaves it on the default budget.
	OutcomeAcceptanceScenariosNotPushed = "acceptance_scenarios_not_pushed"
)

// pullRequestAcceptanceScenariosPushedBody is the wire shape for
// Outcome=="acceptance_scenarios_pushed": the scenario-corpus commit's
// coordinates plus the persisted scenario ids and the FULL served retirement
// entries merged into retired.yaml. The backend decodes it from the same
// pullRequestBody union as every other variant (retired element tags mirror
// scenario.RetiredEntry).
type pullRequestAcceptanceScenariosPushedBody struct {
	Outcome     string                  `json:"outcome"`
	Branch      string                  `json:"branch"`
	HeadSHA     string                  `json:"head_sha"`
	BaseSHA     string                  `json:"base_sha"`
	ScenarioIDs []string                `json:"scenario_ids,omitempty"`
	Retired     []scenario.RetiredEntry `json:"retired,omitempty"`
}

// pullRequestAcceptanceRetirementDroppedBody is the wire shape for
// Outcome=="acceptance_scenario_retirement_dropped": the served retirement
// entries that were NOT persisted and the exit path that dropped them. No head
// fields — nothing was pushed.
type pullRequestAcceptanceRetirementDroppedBody struct {
	Outcome string                  `json:"outcome"`
	Retired []scenario.RetiredEntry `json:"retired"`
	Reason  string                  `json:"reason"`
}

// pullRequestAcceptanceScenariosNotPushedBody is the wire shape for
// Outcome=="acceptance_scenarios_not_pushed" (#5307): the persist step's
// non-push outcome, whether a push was attempted (true only when
// PushCommittedBranch was invoked and errored, so the push may have landed),
// the redacted bounded reason and the run branch. No head fields.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's server.pullRequestBody fields of the same name (the
// ship_acceptance_scenarios_not_pushed pair in backend/internal/wirecontract).
type pullRequestAcceptanceScenariosNotPushedBody struct {
	Outcome        string `json:"outcome"`
	PersistOutcome string `json:"persist_outcome"`
	PushAttempted  bool   `json:"push_attempted,omitempty"`
	Reason         string `json:"reason"`
	Branch         string `json:"branch,omitempty"`
}

// MaxAcceptanceVerdictBytes is the runner-side bound on the acceptance
// verdict body shipped to POST /v0/runs/{run_id}/acceptance (E72.11 / #3447).
// It MIRRORS the backend's maxAcceptanceBundleBytes
// (backend/internal/server/acceptance.go, 256 KiB) — a plain const in both
// modules (#3106 rule), kept in LOCKSTEP by hand because the two modules
// cannot import each other; TestMaxAcceptanceVerdictBytesValue pins this
// side's number and names the backend const to update with it. A skew in
// either direction is absorbed at runtime, not by discovery: the backend
// declares the limit it enforces as details.limit_bytes on its 413, and the
// ship site re-bounds ONCE to that value (AcceptanceBodyTooLargeError). The
// number matches the sibling transcript ship bound
// (acceptanceTranscriptShipMaxBytes in runner/cmd/fishhawk-runner) for the
// same reason: both endpoints cap at the same backend const.
const MaxAcceptanceVerdictBytes = 256 * 1024

// AcceptanceEvidenceFieldBytes is the STARTING per-field cap
// BoundAcceptanceVerdict elides each criterion prose field (and the top-level
// notes) to when the verdict is over MaxAcceptanceVerdictBytes; 2 KiB is the
// per-criterion evidence size the 256 KiB backend cap was sized against (a 25
// × ~2 KiB verdict plus a 25-scenario replay block lands with headroom), so
// a verdict that is over the cap by prose alone usually fits after the first
// pass. The ladder halves it toward MinAcceptanceEvidenceFieldBytes.
const AcceptanceEvidenceFieldBytes = 2048

// MinAcceptanceEvidenceFieldBytes is the per-field FLOOR of the elision
// ladder: below 128 bytes a head+tail excerpt no longer carries the leading
// classification and the trailing summary the elision exists to preserve, so
// the ladder stops here, drops notes, and reports Fits=false rather than
// shipping a verdict whose evidence is all marker.
const MinAcceptanceEvidenceFieldBytes = 128

// acceptanceProseKeys are the per-criterion fields BoundAcceptanceVerdict may
// elide: agent-authored free text with no structural meaning to the backend.
// id and result are NEVER touched (join key + enum the gate reads);
// undecidable_reason IS elided but stays non-whitespace by construction (the
// elision trims before cutting, so the head starts on a non-space byte), which
// keeps the #2512 presence rule the backend re-validates.
var acceptanceProseKeys = []string{
	"observed", "expected", "steps_taken", "expectation_basis", "repro_handle", "undecidable_reason",
}

// AcceptanceBoundReport describes what BoundAcceptanceVerdict did to a body.
type AcceptanceBoundReport struct {
	// Bounded is true when the body was over maxBytes and elision ran; a
	// body that already fit is returned byte-identical with Bounded=false.
	Bounded bool
	// Fits is true when the returned body is within maxBytes. Bounded &&
	// !Fits means the ladder reached its floor (notes dropped, every prose
	// field at MinAcceptanceEvidenceFieldBytes) and the body is STILL over —
	// the caller ships it anyway and lets the backend's 413 name the strand.
	Fits bool
	// OriginalBytes / ShippedBytes are the input and output lengths.
	OriginalBytes int
	ShippedBytes  int
	// FieldCapBytes is the per-field cap the returned body was elided at (0
	// when not bounded); FieldsElided counts the prose fields (criteria rows
	// + notes) whose text was actually cut at that cap.
	FieldCapBytes int
	FieldsElided  int
	// NotesDropped is true when the top-level notes field was removed at the
	// floor because the elided body still did not fit.
	NotesDropped bool
}

// BoundAcceptanceVerdict bounds an ALREADY-VALIDATED, already-redacted
// acceptance verdict body to maxBytes before it ships (E72.11 / #3447). A body
// that already fits is returned BYTE-IDENTICAL (the ship signature is over
// these bytes, and the common case must not be re-marshalled). Otherwise each
// criteria row's prose fields (acceptanceProseKeys — only when the value is a
// JSON string) and the top-level notes are elided to a rune-safe head+tail
// excerpt with an explicit "… [truncated N bytes] …" marker (the #1791 / #3408
// TruncateReason shape), the body is re-marshalled and MEASURED, and the
// per-field cap is halved from AcceptanceEvidenceFieldBytes toward
// MinAcceptanceEvidenceFieldBytes until the MARSHALLED body fits; at the floor
// notes are dropped outright; a body still over then returns Fits=false with
// a nil error (the caller ships and classifies on the backend's answer).
//
// Measuring the serialized form is the point (#2570): encoding/json HTML-
// escapes <, > and & to six-byte sequences and replaces invalid UTF-8 with the
// three-byte U+FFFD, so a raw-length clamp can GROW on re-marshal. Cuts land
// on rune boundaries (utf8.RuneStart) for the same reason. Never touched:
// verdict, failure_mode, criteria[].id, criteria[].result, target_url,
// evidence_hashes, replay, transcript — the fields the backend gate, the
// scenario attribution and the transcript cross-check read. The full
// unbounded verdict still reaches the trace bundle's acceptance_evidence
// event; only the wire body shrinks. A non-object, multi-object or null body
// is refused with an error (the InjectReplay pattern).
func BoundAcceptanceVerdict(body []byte, maxBytes int) ([]byte, AcceptanceBoundReport, error) {
	rep := AcceptanceBoundReport{OriginalBytes: len(body), ShippedBytes: len(body)}
	if maxBytes <= 0 {
		return nil, rep, fmt.Errorf("upload: bound acceptance verdict: max bytes must be positive, got %d", maxBytes)
	}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil, rep, fmt.Errorf("upload: bound acceptance verdict: verdict body is not a JSON object: %w", err)
	}
	if dec.More() {
		return nil, rep, errors.New("upload: bound acceptance verdict: verdict body must be a single JSON object")
	}
	if fields == nil {
		return nil, rep, errors.New("upload: bound acceptance verdict: verdict body is null")
	}
	if len(body) <= maxBytes {
		rep.Fits = true
		return body, rep, nil
	}
	rep.Bounded = true

	// Decode the criteria rows ONCE; each ladder step re-elides from these
	// originals (never from the previous step's output, so a marker is never
	// truncated inside another marker).
	var rows []map[string]json.RawMessage
	if raw, ok := fields["criteria"]; ok {
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, rep, fmt.Errorf("upload: bound acceptance verdict: criteria is not an array of objects: %w", err)
		}
	}
	var notes string
	hasNotes := false
	if raw, ok := fields["notes"]; ok {
		if err := json.Unmarshal(raw, &notes); err == nil {
			hasNotes = true
		}
	}

	for capBytes := AcceptanceEvidenceFieldBytes; ; capBytes /= 2 {
		if capBytes < MinAcceptanceEvidenceFieldBytes {
			capBytes = MinAcceptanceEvidenceFieldBytes
		}
		out, elided, err := marshalElidedVerdict(fields, rows, notes, hasNotes, capBytes)
		if err != nil {
			return nil, rep, err
		}
		rep.FieldCapBytes = capBytes
		rep.FieldsElided = elided
		rep.ShippedBytes = len(out)
		if len(out) <= maxBytes {
			rep.Fits = true
			return out, rep, nil
		}
		if capBytes > MinAcceptanceEvidenceFieldBytes {
			continue
		}
		// Floor reached: drop notes outright and re-measure once.
		if hasNotes {
			rep.NotesDropped = true
			out, elided, err = marshalElidedVerdict(fields, rows, "", false, capBytes)
			if err != nil {
				return nil, rep, err
			}
			rep.FieldsElided = elided
			rep.ShippedBytes = len(out)
			if len(out) <= maxBytes {
				rep.Fits = true
				return out, rep, nil
			}
		}
		rep.Fits = false
		return out, rep, nil
	}
}

// marshalElidedVerdict re-marshals fields with every criteria prose field and
// the notes elided to capBytes, returning the body and the count of fields
// whose text was actually cut. hasNotes=false removes the notes key entirely.
func marshalElidedVerdict(fields map[string]json.RawMessage, rows []map[string]json.RawMessage, notes string, hasNotes bool, capBytes int) ([]byte, int, error) {
	elided := 0
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		out[k] = v
	}
	if rows != nil {
		bounded := make([]map[string]json.RawMessage, len(rows))
		for i, row := range rows {
			nrow := make(map[string]json.RawMessage, len(row))
			for k, v := range row {
				nrow[k] = v
			}
			for _, key := range acceptanceProseKeys {
				raw, ok := row[key]
				if !ok {
					continue
				}
				var s string
				if err := json.Unmarshal(raw, &s); err != nil {
					continue // not a JSON string: never touched
				}
				cut := elideRunes(s, capBytes)
				if cut == s {
					continue
				}
				enc, err := json.Marshal(cut)
				if err != nil {
					return nil, 0, fmt.Errorf("upload: bound acceptance verdict: marshal %s: %w", key, err)
				}
				nrow[key] = enc
				elided++
			}
			bounded[i] = nrow
		}
		enc, err := json.Marshal(bounded)
		if err != nil {
			return nil, 0, fmt.Errorf("upload: bound acceptance verdict: marshal criteria: %w", err)
		}
		out["criteria"] = enc
	}
	if hasNotes {
		cut := elideRunes(notes, capBytes)
		if cut != notes {
			enc, err := json.Marshal(cut)
			if err != nil {
				return nil, 0, fmt.Errorf("upload: bound acceptance verdict: marshal notes: %w", err)
			}
			out["notes"] = enc
			elided++
		}
	} else {
		delete(out, "notes")
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, 0, fmt.Errorf("upload: bound acceptance verdict: marshal verdict body: %w", err)
	}
	return b, elided, nil
}

// elideRunes is TruncateReason's head+tail elision cut on RUNE boundaries: a
// string over max bytes is trimmed, then reduced to a head + a
// "\n… [truncated N bytes] …\n" marker + a tail, with the head end snapped
// backward and the tail start snapped forward via utf8.RuneStart so no
// multi-byte character is split (a split byte would marshal as a three-byte
// U+FFFD and GROW the body being bounded). The result never exceeds max and
// is always valid UTF-8 when the input was. Trimming BEFORE cutting keeps a
// non-whitespace input's head non-whitespace (the undecidable_reason
// presence rule). A string that already fits is returned unchanged.
func elideRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	const markerFmt = "\n… [truncated %d bytes] …\n"
	upper := fmt.Sprintf(markerFmt, len(s))
	keep := max - len(upper)
	if keep <= 0 {
		return clampRunes(s, max)
	}
	head := keep / 2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - (keep - head)
	if tailStart < head {
		tailStart = head
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	elided := tailStart - head
	marker := fmt.Sprintf(markerFmt, elided)
	return s[:head] + marker + s[tailStart:]
}

// AcceptanceBodyTooLargeError is the concrete error behind
// ErrAcceptanceBodyTooLarge (E72.11 / #3447): the backend's 413 body_too_large
// answer to ShipAcceptance, carrying the details.limit_bytes it declared (0
// when the response carried none — a backend older than the field). errors.Is
// matches ErrAcceptanceBodyTooLarge.
type AcceptanceBodyTooLargeError struct {
	// LimitBytes is the backend-declared cap (details.limit_bytes), 0 if absent.
	LimitBytes int
	// Detail is the brief response body excerpt.
	Detail string
}

func (e *AcceptanceBodyTooLargeError) Error() string {
	return fmt.Sprintf("%s (limit_bytes=%d): %s", ErrAcceptanceBodyTooLarge.Error(), e.LimitBytes, e.Detail)
}

// Is makes errors.Is(err, ErrAcceptanceBodyTooLarge) true for the typed error.
func (*AcceptanceBodyTooLargeError) Is(target error) bool {
	return target == ErrAcceptanceBodyTooLarge
}

// parseErrorLimitBytes extracts error.details.limit_bytes from an error
// envelope body, 0 when absent or unparseable (fail-open: the ship site
// treats 0 as "no declared limit" and does not re-bound).
func parseErrorLimitBytes(detail string) int {
	var env struct {
		Error struct {
			Details struct {
				LimitBytes int `json:"limit_bytes"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(detail), &env); err != nil {
		return 0
	}
	if env.Error.Details.LimitBytes < 0 {
		return 0
	}
	return env.Error.Details.LimitBytes
}

// InjectReplay sets the top-level `replay` field on an ALREADY-VALIDATED
// acceptance verdict body (E72.4 / #3328). The agent-facing verdict schema is
// closed and does not admit `replay` (validateAcceptanceVerdict decodes with
// DisallowUnknownFields, so an agent-authored `replay` is refused before this
// runs); the runner injects the set it computed from the LOADED corpus files
// AFTER validation and BEFORE redaction, so the backend's attribution source is
// never agent prose. It refuses a body that already carries `replay` (a
// double-injection or a validation bypass) and any body that is not a single
// JSON object.
func InjectReplay(body []byte, set scenario.ReplaySet) ([]byte, error) {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil, fmt.Errorf("upload: inject replay: verdict body is not a JSON object: %w", err)
	}
	if dec.More() {
		return nil, errors.New("upload: inject replay: verdict body must be a single JSON object")
	}
	if fields == nil {
		return nil, errors.New("upload: inject replay: verdict body is null")
	}
	if _, present := fields["replay"]; present {
		return nil, errors.New("upload: inject replay: verdict body already carries a replay field")
	}
	if set.Scenarios == nil {
		set.Scenarios = []scenario.ReplayedScenario{}
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return nil, fmt.Errorf("upload: inject replay: marshal replay set: %w", err)
	}
	fields["replay"] = raw
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("upload: inject replay: marshal verdict body: %w", err)
	}
	return out, nil
}

// AcceptanceTranscript is the acceptance transcript wire shape (E72.5 /
// #3329): the per-criterion record the acceptance agent writes beside its
// verdict, which the runner validates (validateAcceptanceTranscript, the twin
// of the backend validator), redacts and ships to
// POST /v0/runs/{run_id}/acceptance/transcript BEFORE the verdict.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceTranscriptBody (backend/internal/server/
// acceptance_transcript.go); the wirecontract manifest pins the pair ModeExact.
type AcceptanceTranscript struct {
	Criteria  []AcceptanceTranscriptCriterion `json:"criteria"`
	TargetURL string                          `json:"target_url,omitempty"`
}

// AcceptanceTranscriptCriterion is one criterion's transcript.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceTranscriptCriterion; the wirecontract manifest pins the
// pair ModeExact.
type AcceptanceTranscriptCriterion struct {
	ID        string                        `json:"id"`
	Seed      string                        `json:"seed,omitempty"`
	Requests  []AcceptanceTranscriptRequest `json:"requests"`
	Assertion string                        `json:"assertion"`
	Outcome   string                        `json:"outcome"`
	WallMs    int                           `json:"wall_ms"`
}

// AcceptanceTranscriptRequest is one request/response pair. Bodies are
// redacted by the runner and stored-only on the backend (never rendered).
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceTranscriptRequest; the wirecontract manifest pins the
// pair ModeExact.
type AcceptanceTranscriptRequest struct {
	Method       string `json:"method"`
	Path         string `json:"path"`
	RequestBody  string `json:"request_body,omitempty"`
	Status       int    `json:"status"`
	ResponseBody string `json:"response_body,omitempty"`
	ElapsedMs    int    `json:"elapsed_ms"`
}

// AcceptanceTranscriptRef is the runner-injected verdict field naming the
// already-persisted transcript: both values are BACKEND-minted (the ship
// response's id and hash), which is why InjectTranscript is safe to run AFTER
// the verdict's redaction.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's acceptanceTranscriptRef; the wirecontract manifest pins the pair
// ModeExact.
type AcceptanceTranscriptRef struct {
	ArtifactID  string `json:"artifact_id"`
	ContentHash string `json:"content_hash"`
}

// ShipAcceptanceTranscriptArgs collects everything ShipAcceptanceTranscript
// needs. Body is the validated + redacted transcript bytes; they are the bytes
// the backend verifies the signature against and stores verbatim.
type ShipAcceptanceTranscriptArgs struct {
	RunID      string
	StageID    string
	Body       []byte
	PrivateKey ed25519.PrivateKey
}

// ShipAcceptanceTranscriptResult is the (id, stage, content_hash, idempotent)
// tuple the backend echoes on 201 / 200.
type ShipAcceptanceTranscriptResult struct {
	ID          string `json:"id"`
	StageID     string `json:"stage_id"`
	ContentHash string `json:"content_hash"`
	Idempotent  bool   `json:"idempotent"`
}

// ShipAcceptanceTranscript signs the transcript bytes and POSTs them to
// /v0/runs/{run_id}/acceptance/transcript?stage_id=… (E72.5 / #3329), with
// the ShipAcceptance CLASSIFICATION contract but deliberately NOT its
// terminal-egress budget (#4077): the transcript is best-effort — on failure
// the verdict ships without the ref — so transient failures (5xx, network)
// retry on the SHORT blip budget; permanent failures bubble up:
//
//   - 400 acceptance_transcript_invalid → ErrAcceptanceTranscriptInvalid
//   - 401 signature_*                   → ErrSignatureRejected
//   - 404 stage/key                     → ErrNotFound
func (c *Client) ShipAcceptanceTranscript(ctx context.Context, args ShipAcceptanceTranscriptArgs) (*ShipAcceptanceTranscriptResult, error) {
	if len(args.Body) == 0 {
		return nil, errors.New("upload: empty acceptance transcript body")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	digest := sha256.Sum256(args.Body)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/runs/%s/acceptance/transcript?stage_id=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
	)

	maxRetries, backoff := c.retryPolicy()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(args.Body))
		if err != nil {
			return nil, fmt.Errorf("upload: build acceptance transcript request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		req.Header.Set("Accept", "application/json")
		req.ContentLength = int64(len(args.Body))

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: ship acceptance transcript: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
			var out ShipAcceptanceTranscriptResult
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				return nil, fmt.Errorf("upload: decode acceptance transcript response: %w", err)
			}
			return &out, nil
		case resp.StatusCode == http.StatusBadRequest:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			if strings.Contains(detail, "acceptance_transcript_invalid") {
				return nil, fmt.Errorf("%w: %s", ErrAcceptanceTranscriptInvalid, detail)
			}
			return nil, fmt.Errorf("upload: ship acceptance transcript: 400: %s", detail)
		case resp.StatusCode == http.StatusUnauthorized:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode >= 500:
			lastErr = statusError("ship acceptance transcript", resp)
			_ = resp.Body.Close()
			continue
		default:
			lastErr = statusError("ship acceptance transcript", resp)
			_ = resp.Body.Close()
			return nil, lastErr
		}
	}
	return nil, fmt.Errorf("upload: ship acceptance transcript exhausted retries: %w", lastErr)
}

// InjectTranscript sets the top-level `transcript` ref on an ALREADY-VALIDATED
// (and already-redacted) acceptance verdict body (E72.5 / #3329), mirroring
// InjectReplay: the closed agent-facing verdict schema does not admit
// `transcript`, so an agent-authored ref is refused by validateAcceptanceVerdict
// before this runs, and the ref injected here carries only backend-minted values
// (the transcript ship response's artifact id and content hash) — which is what
// makes injecting AFTER redaction safe. It refuses a body that already carries
// `transcript` (a double-injection or a validation bypass), a non-object body
// and a null body.
func InjectTranscript(body []byte, ref AcceptanceTranscriptRef) ([]byte, error) {
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return nil, fmt.Errorf("upload: inject transcript: verdict body is not a JSON object: %w", err)
	}
	if dec.More() {
		return nil, errors.New("upload: inject transcript: verdict body must be a single JSON object")
	}
	if fields == nil {
		return nil, errors.New("upload: inject transcript: verdict body is null")
	}
	if _, present := fields["transcript"]; present {
		return nil, errors.New("upload: inject transcript: verdict body already carries a transcript field")
	}
	if ref.ArtifactID == "" || ref.ContentHash == "" {
		return nil, errors.New("upload: inject transcript: ref must carry artifact_id and content_hash")
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return nil, fmt.Errorf("upload: inject transcript: marshal ref: %w", err)
	}
	fields["transcript"] = raw
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("upload: inject transcript: marshal verdict body: %w", err)
	}
	return out, nil
}

// pullRequestChildPushBody is the success-report wire shape ShipPullRequest
// marshals when Args.Outcome == "pushed" (#771). A decomposed child pushes
// onto the shared parent branch without opening a PR, so the body carries the
// pushed commit's branch + SHAs + diff size rather than a PR number/URL, plus
// the agent's optional footer-free PR body on "pushed" (#5192). The
// backend decodes these optional fields from the same pullRequestBody as the
// success and failure variants; kept here so the runner owns the bytes it
// signs.
type pullRequestChildPushBody struct {
	Outcome           string `json:"outcome"`
	Branch            string `json:"branch"`
	HeadSHA           string `json:"head_sha"`
	BaseSHA           string `json:"base_sha"`
	FilesChangedCount int    `json:"files_changed_count"`
	// ApplyPath is the fix-up apply provenance (#1165), populated only on the
	// "fixup_pushed" report. omitempty keeps the "pushed" child-push and
	// "fixup_no_changes" bodies byte-identical when it is unset.
	ApplyPath string `json:"apply_path,omitempty"`
	// Body is the slice agent's FOOTER-FREE pull-request description (#5192),
	// populated ONLY on the "pushed" child-push report and only when the agent
	// authored one. The backend persists it on the child's child_pushed audit
	// entry and splices its `## Test plan` / `## Notes` into the parent's
	// consolidated PR. Legacy delivery uses fitChildPushPRBody. Capable
	// delivery fits with optional status and proof fields inside the cap. The `body` tag matches the
	// backend's pullRequestBody.Body, so DisallowUnknownFields accepts it.
	Body string `json:"body,omitempty"`

	// ResolvedPaths .. ResolutionPatchUnavailableDetail are the OPTIONAL
	// resolution summary of a "conflict_resolution_pushed" report (#4795),
	// populated only when the backend advertised conflict_resolution_summary.
	// omitempty keeps every other outcome, and every pre-#4795 report,
	// byte-identical.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// backend's pullRequestBody (backend/internal/server/pullrequest.go); the
	// ship_child_push pair in backend/internal/wirecontract pins them.
	ResolvedPaths []string `json:"resolved_paths,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolvedPathsTruncated bool `json:"resolved_paths_truncated,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatch string `json:"resolution_patch,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchTruncated bool `json:"resolution_patch_truncated,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchUnavailableReason string `json:"resolution_patch_unavailable_reason,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchUnavailableDetail string `json:"resolution_patch_unavailable_detail,omitempty"`

	// PatchCoverageOutcome is the nonce-attested patch-coverage outcome
	// (#5825), populated ONLY on the "fixup_pushed" report and only when the
	// caller set it (the backend advertised supports_patch_coverage_outcome).
	// omitempty keeps every other outcome, and every report without it,
	// byte-identical.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// backend's pullRequestBody.PatchCoverageOutcome (the ship_child_push pair
	// in backend/internal/wirecontract).
	PatchCoverageOutcome string `json:"patch_coverage_outcome,omitempty"`

	// CROSS-MODULE WIRE CONTRACT: flat ADR-174 fields shared by ship_child_push
	// and ship_failure with the server pullRequestBody union.
	PRBodyStatus        string `json:"pr_body_status,omitempty"`
	PRBodyRawBytes      *int   `json:"pr_body_raw_bytes,omitempty"`
	PRBodyCopy          string `json:"pr_body_copy,omitempty"`
	PRBodyPriorStatus   string `json:"pr_body_prior_status,omitempty"`
	PRBodyPriorBytes    *int   `json:"pr_body_prior_bytes,omitempty"`
	PRBodyRunID         string `json:"pr_body_run_id,omitempty"`
	PRBodyStageID       string `json:"pr_body_stage_id,omitempty"`
	PRBodyReportAttempt string `json:"pr_body_report_attempt,omitempty"`
	PRBodyTraceAttempt  string `json:"pr_body_trace_attempt,omitempty"`
	PRBodyBundleSHA256  string `json:"pr_body_bundle_sha256,omitempty"`
	PRBodySHA256        string `json:"pr_body_sha256,omitempty"`
	PRBodyResumed       bool   `json:"pr_body_resumed,omitempty"`
}

// shrinkConflictResolutionSummary budgets a conflict_resolution_pushed
// report's resolution summary (#4795) so the MARSHALLED body fits maxBytes,
// mirroring shrinkMergeCandidateBodyFields: JSON escapes `<`, `>`, `&` and
// control bytes to six bytes each, so a raw-length budget can still encode
// past the backend's cap and a 413 would lose the terminal report. The ladder:
//
//  1. truncate the patch, keeping its HEAD, rune-safe, and set
//     resolution_patch_truncated;
//  2. when not even one rune of patch fits, DROP the patch and ship reason
//     resolution_patch_exceeds_report_cap with no detail;
//  3. only then cut the path list to its largest fitting prefix (at least one
//     path, because the backend requires a non-empty list beside any summary
//     field) and set resolved_paths_truncated.
//
// It never touches the push coordinates. It returns false only when even one
// path does not fit, in which case every summary field is cleared and the
// legacy body ships.
func shrinkConflictResolutionSummary(body *pullRequestChildPushBody, maxBytes int) bool {
	fits := func() bool {
		over, ok := marshalOverflow(body, maxBytes)
		return ok && over <= 0
	}
	if fits() {
		return true
	}
	if original := body.ResolutionPatch; original != "" {
		body.ResolutionPatchTruncated = true
		lo, hi := 0, len(original) // hi does not fit
		for hi-lo > 1 {
			mid := lo + (hi-lo)/2
			body.ResolutionPatch = clampRunes(original, mid)
			if fits() {
				lo = mid
			} else {
				hi = mid
			}
		}
		if cut := clampRunes(original, lo); cut != "" {
			body.ResolutionPatch = cut
			if fits() {
				return true
			}
		}
		body.ResolutionPatch = ""
		body.ResolutionPatchTruncated = false
		body.ResolutionPatchUnavailableReason = ResolutionPatchExceedsReportCap
		body.ResolutionPatchUnavailableDetail = ""
		if fits() {
			return true
		}
	}
	if paths := body.ResolvedPaths; len(paths) > 1 {
		body.ResolvedPathsTruncated = true
		lo, hi := 1, len(paths) // hi does not fit
		for hi-lo > 1 {
			mid := lo + (hi-lo)/2
			body.ResolvedPaths = paths[:mid]
			if fits() {
				lo = mid
			} else {
				hi = mid
			}
		}
		body.ResolvedPaths = paths[:lo]
		if fits() {
			return true
		}
	}
	body.ResolvedPaths = nil
	body.ResolvedPathsTruncated = false
	body.ResolutionPatch = ""
	body.ResolutionPatchTruncated = false
	body.ResolutionPatchUnavailableReason = ""
	body.ResolutionPatchUnavailableDetail = ""
	return fits()
}

// childPushPRBodyCutBackoff is how far back a child-push body cut looks for a
// newline to end on (#5192 C4).
const childPushPRBodyCutBackoff = 512

// cutChildPushPRBody cuts s to at most max bytes for the child-push report
// (#5192 C4). It wraps clampRunes — which the park and failure paths share and
// which stays unchanged — and BACKS THE CUT OFF so a size cut can never mint a
// wrong closing reference: to the last newline when one lies within the final
// childPushPRBodyCutBackoff bytes of the cut, otherwise past any trailing `#`
// plus digit run, so `Fixes #5121` cut mid-number never leaves `Fixes #51`.
// A string that already fits is returned unchanged.
func cutChildPushPRBody(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := clampRunes(s, max)
	if i := strings.LastIndexByte(cut, '\n'); i >= 0 && len(cut)-i <= childPushPRBodyCutBackoff {
		return cut[:i]
	}
	end := len(cut)
	for end > 0 && cut[end-1] >= '0' && cut[end-1] <= '9' {
		end--
	}
	if end > 0 && cut[end-1] == '#' {
		return cut[:end-1]
	}
	return cut
}

// fitChildPushPRBody bounds the agent PR body raw a "pushed" child-push report
// carries (#5192) and returns the text to send in env.Body.
//
// TWO BOUNDS, ONE MARKER. The text is held to MaxHeldCommitPRBodyBytes (the
// same 8 KiB the #2570 park carries) AND the MARSHALLED envelope to
// MaxPullRequestReportBytes, because encoding/json's escape expansion (six
// bytes per `<`) can push an 8 KiB body past the backend's 32 KiB cap. Whenever
// EITHER bound cuts, the result is a cut prefix plus exactly one
// heldCommitPRBodyTruncationMarker, and the cut reserves the marker's bytes, so
// len(result) <= MaxHeldCommitPRBodyBytes on EVERY path — including a body of
// 8 KiB or less that only the envelope fit cuts (#5192 C2). An uncut body is
// returned verbatim with no marker.
//
// NOT shrinkHeldCommitPRBody (#5192 C5): that helper returns early and UNMARKED
// whenever the text it is handed already fits, so handing it a pre-marker cut
// ships zero markers exactly when the bare cut fits but the marked one does
// not. Here every cut candidate carries the marker, and the largest fitting
// one is found by binary search over measured marshalled bytes.
//
// DROP RATHER THAN 413. When not even MinHeldCommitPRBodyBytes of retained text
// fits, the body is dropped (""): this report drives the child stage's terminal
// transition and must never be refused over optional text.
func fitChildPushPRBody(env pullRequestChildPushBody, raw string) string {
	return fitMarkedChildBody(env, raw, heldCommitPRBodyTruncationMarker)
}

func fitMarkedChildBody(env pullRequestChildPushBody, raw, marker string) string {
	if raw == "" {
		return ""
	}
	fits := func(body string) bool {
		env.Body = body
		over, ok := marshalOverflow(env, MaxPullRequestReportBytes)
		return ok && over <= 0
	}
	if len(raw) <= MaxHeldCommitPRBodyBytes && fits(raw) {
		return raw
	}
	// A cut happens: reserve the marker's bytes so the marked result stays
	// within MaxHeldCommitPRBodyBytes, and never retain the whole raw text.
	candidate := func(n int) string {
		return cutChildPushPRBody(raw, n) + marker
	}
	hi := min(len(raw)-1, MaxHeldCommitPRBodyBytes-len(marker))
	if hi >= MinHeldCommitPRBodyBytes && fits(candidate(hi)) {
		return candidate(hi)
	}
	lo, hi := MinHeldCommitPRBodyBytes, hi-1
	best := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if fits(candidate(mid)) {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 0 {
		return ""
	}
	return candidate(best)
}

const (
	childPRHeader    = "X-Fishhawk-Child-PR-Body"
	childPRCutSuffix = "\n\n_[Child PR text cut. Use the child reference to check the authorized redacted trace. Recover only if both comparisons match.]_"
)

// ChildPRDelivery is local to one child implement pass. Body is the complete
// accepted, already redacted text, or the exact served text on resume.
// ShipTrace updates Receipt on redacted delivery. ShipPullRequest sets Fit on
// enriched success. A fresh conflict pass may reuse only Receipt.
type ChildPRDelivery struct {
	ProbeToken            func() string `json:"-"` // existing run bearer, HEAD only
	Supported             bool
	StageAttempt          string
	Body                  string
	Withheld, Unavailable bool
	Resumed               bool
	PriorStatus           string
	PriorBytes            *int
	CandidateSent         bool // selected at the accepted redacted POST, independent of receipt validity
	Receipt               *ChildPRReceipt
	Fit                   ChildPRFit
}

// ChildPRReceipt is opaque. A baseline delivery can never issue one.
type ChildPRReceipt struct {
	run, stage, attempt, bundle, body string
}

// ChildPRFit describes the selected report, independently of trace recovery.
type ChildPRFit struct {
	Status, Copy string
	RawBytes     *int
}

// Confirmed reports whether the exact upload still describes this pass.
func (d *ChildPRDelivery) Confirmed(runID, stageID string) bool {
	r := d.Receipt
	return r != nil && r.run == runID && r.stage == stageID && r.attempt == d.StageAttempt &&
		r.body == fmt.Sprintf("%x", sha256.Sum256([]byte(d.Body)))
}

func verifiedChildPRReceipt(out *ShipResult, runID, stageID, attempt, body string, digest [32]byte) *ChildPRReceipt {
	if out == nil || out.RunID != runID || out.StageID != stageID || out.Variant != "redacted" ||
		out.StageState != "running" || out.ContentHash != hex.EncodeToString(digest[:]) {
		return nil
	}
	return &ChildPRReceipt{runID, stageID, attempt, out.ContentHash, fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
}

// Never carry a probe or an enriched payload across a redirect. A redirect
// target has not confirmed support for this dispatch.
func (c *Client) deliver(req *http.Request, pinned bool) (*http.Response, error) {
	if !pinned {
		return c.HTTP.Do(req)
	}
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

func (c *Client) childSupported(ctx context.Context, runID, stageID string, d *ChildPRDelivery) bool {
	if d == nil || !d.Supported || d.StageAttempt == "" {
		return false
	}
	// Reserve time for baseline delivery even on a short terminal budget.
	limit := time.Second
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/4)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.BaseURL+"/v0/stages/"+url.PathEscape(stageID)+"/prompt-render", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Cache-Control", "no-cache, no-store")
	req.Header.Set(childPRHeader, "v1")
	if d.ProbeToken != nil {
		if token := d.ProbeToken(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	req.Header.Set("X-Fishhawk-Child-Run", runID)
	req.Header.Set("X-Fishhawk-Stage-Attempt", d.StageAttempt)
	resp, err := c.deliver(req, true)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK && len(resp.Header.Values(childPRHeader)) == 1 && resp.Header.Get(childPRHeader) == "v1"
}

// A rolling downgrade can land between HEAD and POST. Only the old strict
// decoder's rejection of an extension field warrants a baseline retry.
func childFieldRejected(full string) bool {
	var e struct {
		Error struct {
			Code    string
			Details struct{ Error string }
		}
	}
	if json.Unmarshal([]byte(full), &e) != nil || e.Error.Code != "pull_request_invalid" {
		return false
	}
	switch e.Error.Details.Error {
	case `json: unknown field "pr_body_status"`, `json: unknown field "pr_body_run_id"`,
		`json: unknown field "pr_body_raw_bytes"`, `json: unknown field "pr_body_copy"`,
		`json: unknown field "pr_body_prior_status"`, `json: unknown field "pr_body_prior_bytes"`,
		`json: unknown field "pr_body_stage_id"`, `json: unknown field "pr_body_report_attempt"`,
		`json: unknown field "pr_body_trace_attempt"`, `json: unknown field "pr_body_bundle_sha256"`,
		`json: unknown field "pr_body_sha256"`, `json: unknown field "pr_body_resumed"`:
		return true
	}
	return false
}

// Non-wire fitting state. Keep the two wire shapes flat for wirecontract.
type childReport struct {
	ChildPRFit
	run, stage, attempt, prior string
	priorBytes                 *int
	resumed                    bool
	receipt                    ChildPRReceipt
}

func newChildReport(args ShipPullRequestArgs) (childReport, string) {
	d := args.ChildPR
	m := childReport{run: args.RunID, stage: args.StageID, attempt: d.StageAttempt, resumed: d.Resumed}
	body := d.Body
	switch {
	case d.Withheld || !utf8.ValidString(body):
		m.Status = "withheld"
		return m, ""
	case body == "" || (!d.Resumed && strings.TrimSpace(body) == ""):
		body = ""
		m.Status = "absent"
	default:
		m.Status = "recorded"
	}
	n := len(body)
	m.RawBytes = &n
	switch {
	case d.Resumed:
		m.Copy = "unknown"
		m.prior, m.priorBytes = d.PriorStatus, d.PriorBytes
	case body == "":
	case d.Confirmed(args.RunID, args.StageID):
		m.Copy, m.receipt = "matched", *d.Receipt
	case d.Unavailable || d.Receipt != nil:
		m.Copy = "unavailable"
	default:
		m.Copy = "unknown"
	}
	return m, body
}

// Preserve the disposition ahead of optional detail. Never shed just
// one digest or send a positive claim without its comparison coordinates.
func (m *childReport) shed() bool {
	switch {
	case m.Copy == "matched":
		m.Copy, m.receipt = "unknown", ChildPRReceipt{}
	case m.Copy != "":
		m.Copy = ""
	case m.priorBytes != nil || m.RawBytes != nil:
		m.priorBytes, m.RawBytes = nil, nil
	case m.prior != "":
		m.prior = ""
	default:
		return false
	}
	return true
}

func (m childReport) push(p *pullRequestChildPushBody) {
	p.PRBodyStatus, p.PRBodyRawBytes, p.PRBodyCopy = m.Status, m.RawBytes, m.Copy
	p.PRBodyPriorStatus, p.PRBodyPriorBytes = m.prior, m.priorBytes
	p.PRBodyRunID, p.PRBodyStageID, p.PRBodyReportAttempt = m.run, m.stage, m.attempt
	p.PRBodyTraceAttempt, p.PRBodyBundleSHA256, p.PRBodySHA256 = m.receipt.attempt, m.receipt.bundle, m.receipt.body
	p.PRBodyResumed = m.resumed
}

func (m childReport) checkpoint(p *pullRequestFailureBody) {
	p.PRBodyStatus, p.PRBodyRawBytes, p.PRBodyCopy = m.Status, m.RawBytes, m.Copy
	p.PRBodyPriorStatus, p.PRBodyPriorBytes = m.prior, m.priorBytes
	p.PRBodyRunID, p.PRBodyStageID, p.PRBodyReportAttempt = m.run, m.stage, m.attempt
	p.PRBodyTraceAttempt, p.PRBodyBundleSHA256, p.PRBodySHA256 = m.receipt.attempt, m.receipt.bundle, m.receipt.body
	p.PRBodyResumed = m.resumed
}

func fitChildReport(args ShipPullRequestArgs, p pullRequestChildPushBody) ([]byte, ChildPRFit) {
	m, raw := newChildReport(args)
	// Test the actual escaped envelope at every step, including the longer
	// drop reason, before deciding which optional fields survive.
	for {
		m.push(&p)
		if len(raw) <= MaxHeldCommitPRBodyBytes {
			p.Body = raw
			if b, _ := json.Marshal(p); len(b) <= MaxPullRequestReportBytes {
				return b, m.ChildPRFit
			}
		}
		if raw != "" {
			p.PRBodyStatus = "truncated"
			p.Body = fitMarkedChildBody(p, raw, childPRCutSuffix)
			if p.Body == "" {
				p.PRBodyStatus = "dropped_over_cap"
			}
			if b, _ := json.Marshal(p); len(b) <= MaxPullRequestReportBytes {
				m.Status = p.PRBodyStatus
				return b, m.ChildPRFit
			}
		}
		if !m.shed() {
			return nil, ChildPRFit{}
		}
	}
}

// Re-run the original ladder with metadata inside the actual envelope.
// Refit the original body and review set, but never restore a longer
// reason. A one-byte label change can move an escape across the middle
// elision and otherwise oscillate between recorded and truncated.
func fitChildCheckpoint(args ShipPullRequestArgs, original pullRequestFailureBody, aggressive bool) ([]byte, ChildPRFit) {
	m, raw := newChildReport(args)
	sourceStatus := m.Status
	if !aggressive {
		original.PRBody = raw
	}
	for {
		p := original
		m.checkpoint(&p)
		if shrinkFailureBodyFields(&p, MaxPullRequestReportBytes) && p.Reason != "" {
			// The legacy JSON shrink appends its marker after the raw
			// clamp. Keep the complete marker inside the capable bound.
			if len(p.PRBody) > MaxHeldCommitPRBodyBytes {
				p.PRBody = clampRunes(raw, MaxHeldCommitPRBodyBytes-len(heldCommitPRBodyTruncationMarker)) + heldCommitPRBodyTruncationMarker
			}
			p.PRBodyStatus = sourceStatus
			switch {
			case raw != "" && p.PRBody == "":
				p.PRBodyStatus = "dropped_over_cap"
			case p.PRBody != raw:
				p.PRBodyStatus = "truncated"
			}
			// Repeat after a disposition change so the final label,
			// including its escape budget, governs the retained text.
			if p.PRBodyStatus != m.Status {
				original.Reason = p.Reason
				m.Status = p.PRBodyStatus
				continue
			}
			b, _ := json.Marshal(p)
			return b, m.ChildPRFit
		}
		if !m.shed() {
			return nil, ChildPRFit{}
		}
		m.Status = sourceStatus
	}
}

// HeldCommitPRText is the agent-authored pull-request title + body a park or
// checkpoint report carries so a held-commit RESUME opens a real pull request
// (#2570). Both fields are omitempty on every body that embeds it, so a report
// shipped WITHOUT recovered text — every pre-#2570 shape — marshals
// BYTE-IDENTICALLY to today, and every signature and content hash over those
// bytes is unchanged.
//
// FOOTER OWNERSHIP (#2570 binding condition 3). PRBody is the agent's body
// WITHOUT the Fishhawk attribution footer. The footer is owned by the OPENING
// runner and appended once at open time (openHeldCommitPR), never persisted
// here — so a resumed PR carries exactly one footer, stamped with the branch and
// audit URL of the run that actually opened it, and truncation can never clip it.
//
// The json tags (title/body) are the runner↔backend WIRE CONTRACT: they are
// byte-identical to the backend's pullRequestBody Title/Body fields
// (backend/internal/server/pullrequest.go), which the success artifact already
// declares — so the backend's DisallowUnknownFields decoder accepts both
// variants with no new decode field.
type HeldCommitPRText struct {
	Title  string `json:"title,omitempty"`
	PRBody string `json:"body,omitempty"`
}

// pullRequestAmendmentParkBody is the amendment-pending park-report wire shape
// ShipPullRequest marshals when Args.Outcome == OutcomeAmendmentPark (#5412).
// No commit was pushed and no PR opened: the body names the amendment ids the
// runner saw pending and, when the fail-open pin succeeded, the checkpoint ref
// and commit the parked tree sits at.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// backend's pullRequestBody decode struct (backend/internal/server/
// pullrequest.go: outcome, pending_amendment_ids, checkpoint_ref,
// checkpoint_sha). Pinned by the shared fixture
// testdata/wire/amendment_park_report.json and the wirecontract
// ship_amendment_park row.
type pullRequestAmendmentParkBody struct {
	Outcome             string   `json:"outcome"`
	PendingAmendmentIDs []string `json:"pending_amendment_ids"`
	CheckpointRef       string   `json:"checkpoint_ref,omitempty"`
	CheckpointSHA       string   `json:"checkpoint_sha,omitempty"`
}

// pullRequestScopeParkBody is the scope-completeness park-report wire shape
// ShipPullRequest marshals when Args.Outcome == "scope_park" (#1231). The held
// commit is already pushed to the run branch, so the body carries the held
// commit's branch + SHAs + the gate-verified tree + the missing declared paths
// rather than a PR number/URL. The json tags
// (branch/head_sha/base_sha/verified_tree_sha/missing_paths) are byte-identical
// to the backend's scope_park pullRequestBody decode struct (which maps 1:1 into
// run.ScopeCompletenessPark, slice 1), the runner↔backend wire contract for the
// park round-trip (the same cross-module convention as pullRequestChildPushBody
// / #771 and ScopeExemption / #1229). Kept here so the runner owns the bytes it
// signs.
type pullRequestScopeParkBody struct {
	Outcome string `json:"outcome"`
	Branch  string `json:"branch"`
	HeadSHA string `json:"head_sha"`
	BaseSHA string `json:"base_sha"`
	TreeSHA string `json:"verified_tree_sha"`
	// MissingPaths carries omitempty (#2501) so an ASSERTION-only park omits the
	// key entirely rather than shipping `"missing_paths":null`. A missing-scope
	// park always populates it, so those bodies stay byte-identical.
	MissingPaths []string `json:"missing_paths,omitempty"`
	// UnsatisfiedAssertions is the second shortfall class (#2501), appended LAST
	// and omitempty so a pure missing-scope park's bytes are unchanged.
	UnsatisfiedAssertions []BindingAssertionReport `json:"unsatisfied_assertions,omitempty"`
	// BuildRequiredPaths is the third shortfall class (#2548), appended LAST and
	// omitempty so every pre-#2548 park body — and therefore every signature and
	// content hash computed over it — is BYTE-IDENTICAL.
	BuildRequiredPaths []string `json:"build_required_paths,omitempty"`

	// HeldCommitPRText is the agent-authored PR title + body the park carries so
	// the exempt resume opens a real pull request (#2570). Appended LAST and
	// fully omitempty, so every pre-#2570 park body is BYTE-IDENTICAL.
	HeldCommitPRText

	// ReviewObligation is the required review the park retains (ADR-140 (#5047)
	// D9), declared LAST and omitempty so a park without one keeps its bytes.
	ReviewObligation *ReviewObligation `json:"review_obligation,omitempty"`
}

// BindingAssertionReport is one unsatisfied operator-declared binding assertion
// carried on a scope_park report (#2501). The json tags (type/path/literal) are
// byte-identical to the backend's run.UnsatisfiedAssertion / the server's
// scope_park decode struct, the runner↔backend wire contract for the
// assertion-class park — the same independent-struct-by-tag convention as
// BindingAssertion (#1171) and ScopeExemption (#1229). A tag drift silently
// empties the park payload the operator reads before deciding.
type BindingAssertionReport struct {
	Type    string `json:"type"`
	Path    string `json:"path"`
	Literal string `json:"literal"`
}

// ShipPullRequestResult is what the backend echoes back. Idempotent
// is true when the upload matched an existing artifact (same
// stage + content_hash) and no new row was inserted.
type ShipPullRequestResult struct {
	ID          string `json:"id"`
	StageID     string `json:"stage_id"`
	ContentHash string `json:"content_hash"`
	PRNumber    int    `json:"pr_number"`
	PRURL       string `json:"pr_url"`
	HeadSHA     string `json:"head_sha"`
	Idempotent  bool   `json:"idempotent"`
}

// ShipPullRequest signs the body and POSTs it to
// /v0/runs/{run_id}/pull-request?stage_id=…. The body is the success PR
// artifact (Args.Body) when Args.Outcome is empty, a failure report when
// Outcome=="failed" (#742), or a decomposed-child push-success report when
// Outcome=="pushed" (#771). Retries network errors and 5xx with exponential
// backoff: the three push reports (see isPushReportOutcome) ride the
// request-local push-report budget, every other outcome the short blip budget.
// Permanent failures bubble up:
//
//   - 400 pull_request_invalid → ErrPullRequestInvalid (runner shipped wrong shape)
//   - 401 signature_*          → ErrSignatureRejected
//   - 404 stage/key            → ErrNotFound
//
// On 201 the backend created a fresh artifact; on 200 the upload
// matched an existing one (Result.Idempotent==true).
//
// A success upload answered by a live supplemental pass continues rather than
// exhausting its blip budget (ADR-140 (#5047) D8): see livePassContinuation. The
// first such answer fixes one bound over the whole remaining call, and exhausting
// it returns ErrLivePassBudgetExhausted with nothing moved. This never reads, arms
// or resets the shared terminal-egress phase.
func (c *Client) ShipPullRequest(ctx context.Context, args ShipPullRequestArgs) (*ShipPullRequestResult, error) {
	body := args.Body
	var extended []byte
	var fit ChildPRFit
	result := args.ChildPR
	if result != nil {
		result.Fit = ChildPRFit{}
		pinned := *result
		args.ChildPR = &pinned
	}
	child := args.ChildPR
	failureCheckpointCleared := false
	switch args.Outcome {
	case "failed":
		// Failure-report POST (#742): build the failure body from the
		// outcome fields rather than the (absent) success artifact. Truncate the
		// reason to fit the backend's 32*1024 body cap (#1791) — a category-B
		// implement failure whose reason embeds the whole multi-module verify
		// output would otherwise 413 body_too_large and strand the stage
		// 'running'. The full text stays in the trace bundle + local log.
		failure := pullRequestFailureBody{
			Outcome:  args.Outcome,
			Category: args.Category,
			Reason:   args.Reason,
			// PR-open checkpoint (#2169): empty on every pre-push failure, so the
			// body stays byte-identical to the legacy shape there.
			Branch:          args.Branch,
			HeadSHA:         args.HeadSHA,
			BaseSHA:         args.BaseSHA,
			VerifiedTreeSHA: args.TreeSHA,
			// E45.86 / #3621: absent on every legacy path (see ResumeKind).
			ResumeKind: args.ResumeKind,
			// Held-commit PR text (#2570): empty everywhere the checkpoint is,
			// so the legacy body stays byte-identical there too.
			HeldCommitPRText: HeldCommitPRText{Title: args.PRTitle, PRBody: args.PRBody},
			ReviewObligation: args.ReviewObligation,
		}
		// Budget the MARSHALLED bytes, not the raw field lengths (#2570): the
		// reason's nominal 30 KiB clamp is applied inside, then the ladder yields
		// fields until the SERIALIZED body fits the backend's cap. A false return
		// means even the emptied envelope is over — ship it anyway and let the
		// backend's 413 plus the bounded aggressive retry below decide, rather
		// than dropping the report the stage's recovery depends on. A body that
		// cannot fit a required review gives up its whole checkpoint instead, and
		// the ladder then re-runs so the report keeps its diagnosis.
		original := failure
		if !shrinkFailureBodyFields(&failure, MaxPullRequestReportBytes) && failure.ReviewObligation != nil && len(failure.ReviewObligation.SupplementalScopeExemptions) > 0 {
			clearFailureCheckpoint(&failure)
			failureCheckpointCleared = true
			failure.Reason = args.Reason
			_ = shrinkFailureBodyFields(&failure, MaxPullRequestReportBytes)
		}
		marshalled, err := json.Marshal(failure)
		if err != nil {
			return nil, fmt.Errorf("upload: marshal pull-request failure body: %w", err)
		}
		body = marshalled
		if child != nil && failure.ResumeKind == "push" {
			extended, fit = fitChildCheckpoint(args, original, false)
		}
	case "pushed", "fixup_pushed", "fixup_no_changes", "conflict_resolution_pushed":
		// Child-push (#771) / fix-up-push (#794) / fix-up no-changes (#856) /
		// conflict-resolution push (#3202) success report: build the push body from the pushed commit details
		// rather than the (absent) PR artifact. All three outcomes share the
		// same wire shape (branch + SHAs + diff size); only the outcome
		// discriminator differs. For "fixup_no_changes" no new commit landed, so
		// HeadSHA is empty and FilesChangedCount is 0 — branch + base_sha pin the
		// unchanged tip for the audit entry.
		push := pullRequestChildPushBody{
			Outcome:           args.Outcome,
			Branch:            args.Branch,
			HeadSHA:           args.HeadSHA,
			BaseSHA:           args.BaseSHA,
			FilesChangedCount: args.FilesChangedCount,
			ApplyPath:         args.ApplyPath,
		}
		// #5192: only the decomposed child's "pushed" report carries the
		// agent's PR body. Prepare both forms before picking one per POST.
		if args.Outcome == "pushed" && child != nil {
			extended, fit = fitChildReport(args, push)
		}
		if args.Outcome == "pushed" && args.PRBody != "" {
			push.Body = fitChildPushPRBody(push, args.PRBody)
		}
		// #5825: only the fix-up push report carries the patch-coverage
		// outcome; every other outcome sharing this shape keeps today's bytes.
		if args.Outcome == "fixup_pushed" {
			push.PatchCoverageOutcome = args.PatchCoverageOutcome
		}
		// #4795: only the conflict-resolution report carries the resolution
		// summary, and only when the caller populated it (the backend advertised
		// the capability); every other report keeps today's signed bytes.
		if args.Outcome == "conflict_resolution_pushed" && len(args.ResolvedPaths) > 0 {
			push.ResolvedPaths = args.ResolvedPaths
			push.ResolvedPathsTruncated = args.ResolvedPathsTruncated
			push.ResolutionPatch = args.ResolutionPatch
			push.ResolutionPatchTruncated = args.ResolutionPatchTruncated
			push.ResolutionPatchUnavailableReason = args.ResolutionPatchUnavailableReason
			push.ResolutionPatchUnavailableDetail = args.ResolutionPatchUnavailableDetail
			_ = shrinkConflictResolutionSummary(&push, MaxPullRequestReportBytes)
		}
		marshalled, err := json.Marshal(push)
		if err != nil {
			return nil, fmt.Errorf("upload: marshal pull-request push body: %w", err)
		}
		body = marshalled
	case OutcomeMergeCandidateVerified:
		// Merge-candidate verify report (ADR-090 D3): the verified head plus
		// the result. The reason keeps its HEAD (it names the cause first),
		// the output its TAIL (the end names the failure) and the failure
		// excerpt its HEAD (optional path, then earliest failures). All are
		// raw-bounded, then the marshalled body is budgeted below so it stays
		// under MaxPullRequestReportBytes whatever the verify command printed.
		reason := args.MergeCandidateReason
		if len(reason) > MaxMergeCandidateReasonBytes {
			reason = strings.ToValidUTF8(reason[:MaxMergeCandidateReasonBytes], "")
		}
		mc := pullRequestMergeCandidateBody{
			Outcome:                      args.Outcome,
			Branch:                       args.Branch,
			HeadSHA:                      args.HeadSHA,
			MergeCandidateResult:         args.MergeCandidateResult,
			MergeCandidateReason:         reason,
			MergeCandidateOutputTail:     boundMergeCandidateTail(args.MergeCandidateOutputTail, MaxMergeCandidateOutputTailBytes),
			MergeCandidateFailures:       boundMergeCandidateFailures(args.MergeCandidateFailures, MaxMergeCandidateFailuresBytes),
			MergeCandidateFailureSummary: args.MergeCandidateFailureSummary,
			MergeCandidateCandidateID:    args.MergeCandidateCandidateID,
			MergeCandidateDiffBaseSHA:    args.MergeCandidateDiffBaseSHA,
			PatchCoverageOutcome:         args.PatchCoverageOutcome,
		}
		// Budget the MARSHALLED bytes, not the raw field lengths (#4250, the
		// #2570 rule): JSON escapes `<`, `>`, `&` and control bytes to six
		// bytes each, so the raw bounds above can still encode past the
		// backend's cap and a 413 would lose the verdict. A false return means
		// even the emptied envelope is over; ship it anyway, as the failure
		// report does.
		_ = shrinkMergeCandidateBodyFields(&mc, MaxPullRequestReportBytes)
		marshalled, err := json.Marshal(mc)
		if err != nil {
			return nil, fmt.Errorf("upload: marshal merge-candidate verify body: %w", err)
		}
		body = marshalled
	case OutcomeAcceptanceScenariosPushed:
		// Acceptance scenario-corpus push report (E72.4 / #3328): the commit
		// coordinates plus the scenario ids and the served retirement entries.
		marshalled, err := json.Marshal(pullRequestAcceptanceScenariosPushedBody{
			Outcome:     args.Outcome,
			Branch:      args.Branch,
			HeadSHA:     args.HeadSHA,
			BaseSHA:     args.BaseSHA,
			ScenarioIDs: args.ScenarioIDs,
			Retired:     args.RetiredScenarios,
		})
		if err != nil {
			return nil, fmt.Errorf("upload: marshal acceptance scenarios-pushed body: %w", err)
		}
		body = marshalled
	case OutcomeAcceptanceScenarioRetirementDropped:
		// Dropped-retirement report (E72.4 / #3328): the served entries that
		// were not persisted and the exit path; no head fields.
		retired := args.RetiredScenarios
		if retired == nil {
			retired = []scenario.RetiredEntry{}
		}
		marshalled, err := json.Marshal(pullRequestAcceptanceRetirementDroppedBody{
			Outcome: args.Outcome,
			Retired: retired,
			Reason:  args.Reason,
		})
		if err != nil {
			return nil, fmt.Errorf("upload: marshal acceptance retirement-dropped body: %w", err)
		}
		body = marshalled
	case OutcomeAcceptanceScenariosNotPushed:
		// Not-pushed persist report (#5307): the non-push outcome, whether a
		// push was attempted, the caller-redacted reason and the run branch.
		marshalled, err := json.Marshal(pullRequestAcceptanceScenariosNotPushedBody{
			Outcome:        args.Outcome,
			PersistOutcome: args.PersistOutcome,
			PushAttempted:  args.PushAttempted,
			Reason:         args.Reason,
			Branch:         args.Branch,
		})
		if err != nil {
			return nil, fmt.Errorf("upload: marshal acceptance scenarios-not-pushed body: %w", err)
		}
		body = marshalled
	case "scope_park":
		// Scope-completeness park report (#1231): no PR was opened (the
		// gate-verified commit landed on the run branch only), so build the park
		// body from the held commit details + the missing declared paths rather
		// than the (absent) PR artifact. The backend records the park payload and
		// transitions the implement stage to awaiting_scope_decision.
		park := pullRequestScopeParkBody{
			Outcome:               args.Outcome,
			Branch:                args.Branch,
			HeadSHA:               args.HeadSHA,
			BaseSHA:               args.BaseSHA,
			TreeSHA:               args.TreeSHA,
			MissingPaths:          args.MissingPaths,
			UnsatisfiedAssertions: args.UnsatisfiedAssertions,
			BuildRequiredPaths:    args.BuildRequiredPaths,
			// Held-commit PR text (#2570) so the exempt resume opens a real PR.
			// Empty on a pre-#2570 runner, where the body is byte-identical.
			HeldCommitPRText: HeldCommitPRText{Title: args.PRTitle, PRBody: args.PRBody},
			ReviewObligation: args.ReviewObligation,
		}
		// Same marshalled-bytes budget as the failure body (#2570).
		_ = shrinkParkBodyFields(&park, MaxPullRequestReportBytes)
		marshalled, err := json.Marshal(park)
		if err != nil {
			return nil, fmt.Errorf("upload: marshal pull-request scope-park body: %w", err)
		}
		body = marshalled
	case OutcomeAmendmentPark:
		// Amendment-pending park report (#5412): signed with args.PrivateKey
		// like every other outcome and retried on network errors and 5xx by
		// the loop below.
		marshalled, err := json.Marshal(pullRequestAmendmentParkBody{
			Outcome:             args.Outcome,
			PendingAmendmentIDs: args.PendingAmendmentIDs,
			CheckpointRef:       args.CheckpointRef,
			CheckpointSHA:       args.CheckpointSHA,
		})
		if err != nil {
			return nil, fmt.Errorf("upload: marshal pull-request amendment-park body: %w", err)
		}
		body = marshalled
	}
	if len(body) == 0 {
		return nil, errors.New("upload: empty pull-request body")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/pull-request?stage_id=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
	)

	// aggressiveRetried guards the single bounded post-4xx retry below (#1791):
	// a 413 body_too_large on a failure report means even the normal-cap body
	// exceeded 32*1024, so re-marshal the reason with the aggressive cap and
	// re-POST exactly once. Only the "failed" outcome carries an operator-facing
	// reason large enough to overflow, so the retry is scoped to it.
	aggressiveRetried := false

	maxRetries, backoff := c.retryPolicy()
	// Zero keeps capBackoff's uncapped doubling for every other outcome.
	var backoffCap time.Duration
	cancel := context.CancelFunc(func() {})
	if isPushReportOutcome(args.Outcome) {
		maxRetries, backoff, backoffCap = c.pushReportRetryPolicy()
		ctx, cancel = c.pushReportEgressContext(ctx)
	}
	defer cancel()
	initialBackoff := backoff

	// opCtx is ctx until the first live answer latches the bound; from then on it
	// governs every sleep, request, body read and retry of the remaining call.
	// Only a success upload (empty outcome) can latch, so the live bound never
	// meets the push-report budget above (ADR-140 (#5047) D8).
	livePass := livePassContinuation{allowance: c.LivePassSettleAllowance}
	if livePass.allowance == 0 {
		livePass.allowance = DefaultLivePassSettleAllowance
	}
	opCtx, cancelOp := ctx, context.CancelFunc(func() {})
	defer func() { cancelOp() }()

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-opCtx.Done():
				if stop := livePass.stopErr(ctx, opCtx); stop != nil {
					return nil, stop
				}
				return nil, fmt.Errorf("upload: ship pull-request: %w: last error: %w", ctx.Err(), lastErr)
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}

		selected := body
		enriched := len(extended) > 0 && c.childSupported(opCtx, args.RunID, args.StageID, child)
		if enriched {
			selected = extended
		}
		digest := sha256.Sum256(selected)
		sigHex := hex.EncodeToString(ed25519.Sign(args.PrivateKey, digest[:]))
		req, err := http.NewRequestWithContext(opCtx, http.MethodPost, endpoint, bytes.NewReader(selected))
		if err != nil {
			return nil, fmt.Errorf("upload: build pull-request request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Fishhawk-Signature", sigHex)
		req.Header.Set("Accept", "application/json")
		// Runner half of the capability handshake on every ship request too
		// (#5647): a HEADER only, so every body stays byte-identical. The
		// backend reads it to stamp the SELF-ASSERTED runner_train_capability
		// observation on a merge_candidate_verified row; an older fishhawkd
		// ignores it.
		req.Header.Set(RunnerCapabilitiesHeader, c.capabilitiesValue())
		req.ContentLength = int64(len(selected))

		resp, err := c.deliver(req, enriched)
		if err != nil {
			lastErr = fmt.Errorf("upload: ship pull-request: %w", err)
			continue
		}

		switch {
		case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
			var out ShipPullRequestResult
			err := json.NewDecoder(resp.Body).Decode(&out)
			_ = resp.Body.Close()
			if err != nil {
				if stop := livePass.stopErr(ctx, opCtx); stop != nil {
					return nil, stop
				}
				return nil, fmt.Errorf("upload: decode pull-request response: %w", err)
			}
			if enriched {
				result.Fit = fit
			}
			return &out, nil
		case resp.StatusCode == http.StatusBadRequest:
			detail, full := readClassifiableBody(resp)
			_ = resp.Body.Close()
			if enriched && attempt < maxRetries && childFieldRejected(full) {
				extended = nil
				lastErr = ErrPullRequestInvalid
				continue
			}
			if strings.Contains(detail, "pull_request_invalid") {
				return nil, fmt.Errorf("%w: %s", ErrPullRequestInvalid, detail)
			}
			return nil, fmt.Errorf("upload: ship pull-request: 400: %s", detail)
		case resp.StatusCode == http.StatusUnauthorized:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusConflict && args.Outcome == OutcomeAmendmentPark:
			// #5412: only the exact amendment_park_not_pending code maps to the
			// typed sentinel; every other 409 keeps the generic status error.
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			if code, ok := errorEnvelopeCode(detail); ok && code == codeAmendmentParkNotPending {
				return nil, fmt.Errorf("%w: %s", ErrAmendmentParkNotPending, detail)
			}
			return nil, statusErrorFromBody("ship pull-request", resp, detail)
		case resp.StatusCode >= 500:
			detail := readBriefBody(resp)
			lastErr = statusErrorFromBody("ship pull-request", resp, detail)
			_ = resp.Body.Close()
			wait, isLive, latched, liveErr := livePass.next(resp, detail, args.Outcome, time.Now())
			if liveErr != nil {
				return nil, liveErr
			}
			if latched {
				opCtx, cancelOp = context.WithDeadline(ctx, livePass.deadline)
				// Latches once. The opening deferred closure already covers this;
				// go vet's lostcancel cannot see through it.
				defer cancelOp()
			}
			if isLive {
				select {
				case <-opCtx.Done():
					return nil, livePass.doneErr(ctx, opCtx)
				case <-time.After(wait):
				}
				// A live answer refills the ordinary blip budget; only this
				// branch does. A custom retry policy's own values come back.
				attempt = -1
				backoff = initialBackoff
			}
			continue
		default:
			lastErr = statusError("ship pull-request", resp)
			_ = resp.Body.Close()
			// Bounded single retry for a 4xx (esp. 413 body_too_large) on a
			// failure report (#1791): the normal-cap body was still rejected, so
			// re-marshal the reason with the aggressive cap, re-sign the smaller
			// bytes, and re-POST exactly once. aggressiveRetried prevents a loop —
			// a persistent 4xx after the retry surfaces lastErr. A non-failed
			// outcome (a real PR artifact) is never rescued: its body is not a
			// truncatable reason, so it fails fast as before.
			if args.Outcome == "failed" && resp.StatusCode >= 400 && resp.StatusCode < 500 && !aggressiveRetried {
				aggressiveRetried = true
				aggressive := pullRequestFailureBody{
					Outcome:  args.Outcome,
					Category: args.Category,
					Reason:   TruncateReason(args.Reason, AggressiveFailureReportReasonBytes),
					// The re-marshal MUST carry the PR-open checkpoint (#2169) too:
					// dropping it here would make a 413-retried failure report
					// silently un-resumable, falling the retry back to a full agent
					// re-run — exactly the ~$4-6 loss the checkpoint exists to avoid.
					Branch:          args.Branch,
					HeadSHA:         args.HeadSHA,
					BaseSHA:         args.BaseSHA,
					VerifiedTreeSHA: args.TreeSHA,
					// The kind must survive the 413 rung too: dropping it would make a
					// push-kind checkpoint arrive as a pr_open one, which is the
					// wrong-commit bug (E45.86 / #3621).
					ResumeKind: args.ResumeKind,
					// The held-commit PR text (#2570) is DELIBERATELY dropped here.
					// This rung exists because even the budgeted body was rejected,
					// so it ships the minimum that still makes the stage recoverable:
					// the checkpoint coordinates (without which the retry re-runs the
					// whole agent) and a 2 KiB reason. Capable children report the loss
					// explicitly and never recover it from issue text.
					//
					// The obligation (ADR-140 (#5047) D9) is NOT droppable here:
					// coordinates without it would read as owing no review.
					ReviewObligation: args.ReviewObligation,
				}
				// A report that already gave up its checkpoint does not get it back.
				if failureCheckpointCleared {
					clearFailureCheckpoint(&aggressive)
				}
				marshalled, mErr := json.Marshal(aggressive)
				if mErr != nil {
					return nil, fmt.Errorf("upload: marshal aggressive pull-request failure body: %w", mErr)
				}
				body = marshalled
				if extended != nil {
					extended, fit = fitChildCheckpoint(args, aggressive, true)
				}
				continue
			}
			return nil, lastErr
		}
	}
	if stop := livePass.stopErr(ctx, opCtx); stop != nil {
		return nil, stop
	}
	return nil, fmt.Errorf("upload: ship pull-request exhausted retries: %w", lastErr)
}

const (
	// ReviewPassRemainingHeader carries the seconds left on a live supplemental
	// pass owner's lifetime, on a review_round_in_flight answer.
	//
	// WIRE VALUE: byte-identical to the backend's reviewPassRemainingHeader
	// (backend/internal/server/review_shutdown.go).
	ReviewPassRemainingHeader = "X-Fishhawk-Review-Pass-Remaining-Seconds"

	// codeReviewRoundInFlight is the backend's error code for a live supplemental
	// pass on POST /v0/runs/{run_id}/pull-request.
	codeReviewRoundInFlight = "review_round_in_flight"

	// DefaultLivePassSettleAllowance is the settle time added to a live pass's
	// remaining lifetime when the continuation bound is fixed.
	DefaultLivePassSettleAllowance = 30 * time.Second

	// maxLivePassRemaining is the largest remaining value the runner believes. A
	// larger one stays an ordinary 5xx rather than an enormous bound.
	maxLivePassRemaining = 24 * time.Hour

	// A live answer's Retry-After is clamped to this window, and an absent or
	// unreadable one takes the default.
	minLivePassWait     = time.Second
	maxLivePassWait     = 60 * time.Second
	defaultLivePassWait = 15 * time.Second
)

// livePassContinuation is one ShipPullRequest call's reading of the backend's
// live-pass answer (ADR-140 (#5047) D8). Only an HTTP 503 whose envelope code is
// review_round_in_flight and whose remaining header is in range proves a live pass:
// anything else stays an ordinary 5xx on the blip budget, and any other answer
// decides. The first such answer fixes deadline at remaining plus the settle
// allowance; a later one cannot extend it. A failure report never waits, since a
// runner's report must land while a pass is live. This is not an unlimited wait
// guarantee: the bound can pass with the pass still running, and that fails the
// stage retryably with nothing moved.
type livePassContinuation struct {
	deadline  time.Time
	allowance time.Duration
}

// next classifies one 5xx answer. wait and isLive tell the caller to poll again,
// latched that this answer fixed the bound.
func (l *livePassContinuation) next(resp *http.Response, detail, outcome string, now time.Time) (wait time.Duration, isLive, latched bool, err error) {
	if outcome != "" {
		return 0, false, false, nil
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		return 0, false, false, nil
	}
	if code, ok := errorEnvelopeCode(detail); !ok || code != codeReviewRoundInFlight {
		return 0, false, false, nil
	}
	remaining, ok := parseLivePassSeconds(resp.Header.Get(ReviewPassRemainingHeader), maxLivePassRemaining)
	if !ok {
		return 0, false, false, nil
	}
	if l.deadline.IsZero() {
		l.deadline = now.Add(remaining + l.allowance)
		latched = true
	}
	if !now.Before(l.deadline) {
		return 0, false, latched, ErrLivePassBudgetExhausted
	}
	return livePassWait(resp.Header.Get("Retry-After")), true, latched, nil
}

// stopErr is why the call must stop now: nil when no bound was ever latched, so
// every such path keeps its existing error bytes. The caller's own error wins over
// the bound's.
func (l *livePassContinuation) stopErr(ctx, opCtx context.Context) error {
	if l.deadline.IsZero() {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if opCtx.Err() != nil {
		return ErrLivePassBudgetExhausted
	}
	return nil
}

// doneErr is stopErr for a wait that observed opCtx end.
func (l *livePassContinuation) doneErr(ctx, opCtx context.Context) error {
	if stop := l.stopErr(ctx, opCtx); stop != nil {
		return stop
	}
	return ctx.Err()
}

// parseLivePassSeconds reads a whole-second count in 1s..maxValue. An absent,
// zero, signed, non-numeric or larger value is not ok.
func parseLivePassSeconds(raw string, maxValue time.Duration) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || seconds < 1 || seconds > uint64(maxValue/time.Second) {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// livePassWait is a live answer's Retry-After delay, clamped to the poll window.
func livePassWait(raw string) time.Duration {
	seconds, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return defaultLivePassWait
	}
	if seconds >= uint64(maxLivePassWait/time.Second) {
		return maxLivePassWait
	}
	return max(time.Duration(seconds)*time.Second, minLivePassWait)
}

// CROSS-MODULE WIRE CONTRACT with backend/internal/server/mcptoken.go.
type mcpTokenBindingRequest struct {
	StageID      string `json:"stage_id"`
	StageAttempt string `json:"stage_attempt"`
	BaseSHA      string `json:"base_sha"`
}

// MCPTokenBinding pins the prompt attempt and runner-reported checkout for
// one invocation. Keep the exact signed representation across key renewals.
type MCPTokenBinding struct {
	body string
}

var (
	mintUUID = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	mintSHA  = regexp.MustCompile(`(?i)^[a-f0-9]{40}$`)
)

// NewMCPTokenBinding returns nil to select ordinary issuance if any
// coordinate is unusable. Never trim or normalize the opaque attempt.
func NewMCPTokenBinding(stageID, stageAttempt, baseSHA string) *MCPTokenBinding {
	if !mintUUID.MatchString(stageID) || stageID == "00000000-0000-0000-0000-000000000000" ||
		strings.TrimSpace(stageAttempt) == "" || !utf8.ValidString(stageAttempt) || !mintSHA.MatchString(baseSHA) {
		return nil
	}
	// A struct containing only strings is always JSON encodable.
	raw, _ := json.Marshal(mcpTokenBindingRequest{
		StageID: stageID, StageAttempt: stageAttempt, BaseSHA: baseSHA,
	})
	return &MCPTokenBinding{body: string(raw)}
}

// MCPTokenBindingError indicates a permanent refusal of the supplied tuple.
// Callers may retire that binding without inspecting a response body.
type MCPTokenBindingError struct {
	StatusCode int
}

func (e *MCPTokenBindingError) Error() string {
	return fmt.Sprintf("upload: mcp-token binding refused (HTTP %d)", e.StatusCode)
}

// FetchMCPTokenArgs collects the inputs for FetchMCPToken.
type FetchMCPTokenArgs struct {
	RunID      string
	PrivateKey ed25519.PrivateKey
	Binding    *MCPTokenBinding // nil signs the ordinary zero-byte body
}

// FetchMCPTokenResult carries a one-time bearer. Older servers may issue
// ordinary grants even for a signed tuple. A 201 does not prove a grant.
type FetchMCPTokenResult struct {
	Token     string    `json:"token"`
	TokenID   string    `json:"token_id"`
	RunID     string    `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// FetchMCPToken signs exactly one POST. The caller owns any subsequent
// request for an ordinary token and must sign its empty body independently.
func (c *Client) FetchMCPToken(ctx context.Context, args FetchMCPTokenArgs) (*FetchMCPTokenResult, error) {
	if args.RunID == "" {
		return nil, errors.New("upload: run_id required")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	var body []byte
	if args.Binding != nil {
		body = []byte(args.Binding.body)
		if len(body) == 0 {
			return nil, errors.New("upload: empty mcp-token binding")
		}
	}
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/runs/%s/mcp-token",
		c.BaseURL, url.PathEscape(args.RunID))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("upload: cannot build mcp-token request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", sigHex)
	req.Header.Set("Accept", "application/json")

	client := c.HTTP
	if args.Binding != nil {
		// Block both a transport rewind and forwarding to another hop.
		req.GetBody = nil
		client = c.boundMintClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("upload: mcp-token transport failed")
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated:
		var out FetchMCPTokenResult
		dec := json.NewDecoder(resp.Body)
		if dec.Decode(&out) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
			return nil, errors.New("upload: invalid mcp-token response")
		}
		if out.Token == "" {
			return nil, errors.New("upload: mcp-token response missing token")
		}
		return &out, nil
	case http.StatusUnauthorized:
		return nil, ErrSignatureRejected
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		if args.Binding != nil && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusConflict) {
			return nil, &MCPTokenBindingError{StatusCode: resp.StatusCode}
		}
		return nil, fmt.Errorf("upload: fetch mcp token: HTTP %d", resp.StatusCode)
	}
}

// boundMintClient leaves the shared client's ordinary redirect policy intact.
func (c *Client) boundMintClient() *http.Client {
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// FetchScopeAmendmentsArgs collects the inputs for FetchScopeAmendments.
// MCPToken is the run-bound fhm_ bearer FetchMCPToken returned — the
// SAME token the agent's poll loop uses, so the backend has exactly one
// agent-side auth path for the amendment surface (#961). No signing
// key: the GET has no body to sign under the Ed25519 scheme.
type FetchScopeAmendmentsArgs struct {
	RunID    string
	MCPToken string
	// WaitSeconds, when POSITIVE, adds the backend's `?wait=N` bounded
	// long-poll: the server holds the request up to N seconds and returns
	// as soon as a pending amendment is decided (#2748's decision park
	// reuses it). Zero or negative omits the query parameter ENTIRELY, so
	// the request is byte-identical to the pre-#2748 shape — that absence
	// is what keeps the #961 pre-commit refresh and the #2601
	// undecided-detection call sites unchanged.
	WaitSeconds int
}

// ScopeAmendmentPath is one requested path + operation inside a
// ScopeAmendment. Operation is "modify" or "create".
type ScopeAmendmentPath struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
}

// ScopeAmendment is one amendment row as the backend's GET
// /v0/runs/{run_id}/scope-amendments returns it. Status is
// pending|approved|denied; only approved rows fold into the runner's
// pre-commit scope refresh.
type ScopeAmendment struct {
	ID             string               `json:"id"`
	RunID          string               `json:"run_id"`
	StageID        string               `json:"stage_id"`
	Paths          []ScopeAmendmentPath `json:"paths"`
	Reason         string               `json:"reason"`
	Status         string               `json:"status"`
	DecisionReason string               `json:"decision_reason,omitempty"`
	DecidedBy      string               `json:"decided_by,omitempty"`
}

// fetchScopeAmendmentsResponse is the GET list envelope.
type fetchScopeAmendmentsResponse struct {
	Items []ScopeAmendment `json:"items"`
}

// FetchScopeAmendments calls GET /v0/runs/{run_id}/scope-amendments
// (E22.X / #961) bearing the run-bound MCP token and returns every
// amendment for the run. The caller filters to approved rows and folds
// their paths into the scope set BEFORE StageScoped runs, so the #960
// verified-tree gates verify the same folded tree that is pushed.
//
// Single-attempt: the refresh is best-effort (ADR-021 degradation) —
// on failure the caller proceeds with the unamended scope and the
// #818/#825 gates still fail loud on any undeclared created file.
func (c *Client) FetchScopeAmendments(ctx context.Context, args FetchScopeAmendmentsArgs) ([]ScopeAmendment, error) {
	if args.RunID == "" {
		return nil, errors.New("upload: run_id required")
	}
	if args.MCPToken == "" {
		return nil, errors.New("upload: mcp token required")
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/scope-amendments",
		c.BaseURL, url.PathEscape(args.RunID))
	// Purely additive: a non-positive WaitSeconds appends NOTHING, keeping
	// the existing call sites' request byte-identical (#2748).
	if args.WaitSeconds > 0 {
		endpoint += "?wait=" + strconv.Itoa(args.WaitSeconds)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("upload: build scope-amendments request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+args.MCPToken)
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upload: fetch scope amendments: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var out fetchScopeAmendmentsResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, fmt.Errorf("upload: decode scope-amendments response: %w", err)
		}
		return out.Items, nil
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, statusError("fetch scope amendments", resp)
	}
}

// RequestScopeAmendmentArgs collects the inputs for RequestScopeAmendment.
// MCPToken is the run-bound fhm_ bearer FetchMCPToken returned — the SAME
// token FetchScopeAmendments and the agent's poll loop use, so the backend
// keeps exactly one agent-side auth path for the amendment surface. No
// signing key: the endpoint authenticates on the bearer alone.
type RequestScopeAmendmentArgs struct {
	RunID    string
	MCPToken string
	Paths    []ScopeAmendmentPath
	Reason   string
}

// requestScopeAmendmentBody is the POST wire shape the backend's
// scopeAmendmentRequest decodes.
type requestScopeAmendmentBody struct {
	Paths  []ScopeAmendmentPath `json:"paths"`
	Reason string               `json:"reason"`
}

// RequestScopeAmendment POSTs a scope-amendment request to
// /v0/runs/{run_id}/scope-amendments bearing the run-bound MCP token, and
// returns the created (pending) amendment row (#2748). The runner uses it to
// turn a recognized migration renumber into an operator DECISION rather than
// a silent substitution.
//
// SINGLE ATTEMPT, no retry: every non-201 outcome is a decision the caller
// falls open on (proceeding with the un-amended scope), so a retry would only
// burn stage wall clock. The three distinguishable refusals get their own
// sentinels — 422 amendment_budget_exhausted, 409 stage_not_implement, 403 —
// so the caller can name the branch it took in its trace event.
func (c *Client) RequestScopeAmendment(ctx context.Context, args RequestScopeAmendmentArgs) (*ScopeAmendment, error) {
	if args.RunID == "" {
		return nil, errors.New("upload: run_id required")
	}
	if args.MCPToken == "" {
		return nil, errors.New("upload: mcp token required")
	}
	if len(args.Paths) == 0 {
		return nil, errors.New("upload: at least one path required")
	}
	if strings.TrimSpace(args.Reason) == "" {
		return nil, errors.New("upload: reason required")
	}

	body, err := json.Marshal(requestScopeAmendmentBody{Paths: args.Paths, Reason: args.Reason})
	if err != nil {
		return nil, fmt.Errorf("upload: marshal scope amendment request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/scope-amendments",
		c.BaseURL, url.PathEscape(args.RunID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("upload: build scope-amendment request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+args.MCPToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upload: request scope amendment: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
		var out ScopeAmendment
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, fmt.Errorf("upload: decode scope-amendment response: %w", err)
		}
		return &out, nil
	case http.StatusUnprocessableEntity:
		return nil, fmt.Errorf("%w: %s", ErrAmendmentBudgetExhausted, readBriefBody(resp))
	case http.StatusConflict:
		return nil, fmt.Errorf("%w: %s", ErrStageNotImplement, readBriefBody(resp))
	case http.StatusForbidden:
		return nil, fmt.Errorf("%w: %s", ErrScopeAmendmentForbidden, readBriefBody(resp))
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, statusError("request scope amendment", resp)
	}
}

// ReportStageProgressArgs collects the inputs for ReportStageProgress. MCPToken
// is the run-bound fhm_ bearer FetchMCPToken returned — the SAME token the
// agent's poll loop and FetchScopeAmendments use, so the backend has one
// agent-side auth path for the progress surface (#2541). No signing key: the
// endpoint authenticates on the bearer.
//
// The five phase fields (#4023) are OPTIONAL: the zero value of each (an empty
// Phase, a nil pointer, a false GateVerifying) omits its key, so a caller that
// sets none of them marshals a body byte-identical to the pre-#4023 one.
type ReportStageProgressArgs struct {
	RunID             string
	StageID           string
	MCPToken          string
	LastEvent         string
	TurnsThisAttempt  int
	TokensThisAttempt int
	// Phase is the stage phase the runner is in: "agent" (an agent invocation
	// is running) or "gate" (the agent exited and the verify gate owns the
	// stage). Empty omits it.
	Phase string
	// PhaseElapsedSeconds is the runner-measured MONOTONIC wall seconds spent
	// in the current phase at report time.
	PhaseElapsedSeconds *int
	// GateBudgetSeconds is the gate phase's total verify-execution budget.
	GateBudgetSeconds *int
	// GateRemainingSeconds is the verify budget left at report time.
	GateRemainingSeconds *int
	// GateVerifying is true while a verify execution is in flight, i.e. the
	// gate budget is being consumed.
	GateVerifying bool
}

// reportStageProgressBody is the POST wire shape. reported_at is server-stamped,
// so it is not sent.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical — options
// included — to the backend's stageProgressReport
// (backend/internal/server/stage_progress.go), registered as the
// stage_progress_report pair in backend/internal/wirecontract. The backend
// decodes under DisallowUnknownFields, so a renamed tag here 400s every
// heartbeat. The gate-phase body is pinned by the shared golden
// testdata/wire/stage_progress_phase.json (#4023).
type reportStageProgressBody struct {
	LastEvent            string `json:"last_event"`
	TurnsThisAttempt     int    `json:"turns_this_attempt"`
	TokensThisAttempt    int    `json:"tokens_this_attempt"`
	Phase                string `json:"phase,omitempty"`
	PhaseElapsedSeconds  *int   `json:"phase_elapsed_seconds,omitempty"`
	GateBudgetSeconds    *int   `json:"gate_budget_seconds,omitempty"`
	GateRemainingSeconds *int   `json:"gate_remaining_seconds,omitempty"`
	GateVerifying        bool   `json:"gate_verifying,omitempty"`
}

// ReportStageProgress POSTs the runner's stage_progress heartbeat to
// /v0/runs/{run_id}/stages/{stage_id}/progress bearing the run-bound MCP token
// (#2541), projecting last_event / turns / tokens — and, when set, the #4023
// phase fields — onto the stage row so an operator poll returns real activity.
//
// SINGLE ATTEMPT, no retry and no backoff — deliberately unlike ShipTrace /
// ShipPlan: the next ~15s heartbeat supersedes a lost report, so a retry would
// only pile work behind a slow backend. 204/200 → nil; every other status and
// every transport error → a wrapped error for the caller to log and drop.
func (c *Client) ReportStageProgress(ctx context.Context, args ReportStageProgressArgs) error {
	if args.RunID == "" || args.StageID == "" {
		return errors.New("upload: run_id and stage_id required")
	}
	if args.MCPToken == "" {
		return errors.New("upload: mcp token required")
	}

	body, err := json.Marshal(reportStageProgressBody{
		LastEvent:            args.LastEvent,
		TurnsThisAttempt:     args.TurnsThisAttempt,
		TokensThisAttempt:    args.TokensThisAttempt,
		Phase:                args.Phase,
		PhaseElapsedSeconds:  args.PhaseElapsedSeconds,
		GateBudgetSeconds:    args.GateBudgetSeconds,
		GateRemainingSeconds: args.GateRemainingSeconds,
		GateVerifying:        args.GateVerifying,
	})
	if err != nil {
		return fmt.Errorf("upload: marshal stage progress: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/stages/%s/progress",
		c.BaseURL, url.PathEscape(args.RunID), url.PathEscape(args.StageID))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("upload: build stage progress request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+args.MCPToken)
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("upload: report stage progress: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	default:
		return statusError("report stage progress", resp)
	}
}

// ReportRunnerFailureArgs collects the inputs for ReportRunnerFailure (#3598).
// MCPToken is the run-bound fhm_ bearer FetchMCPToken returned; StageAttempt is
// the FetchedPrompt.StageAttempt token of THIS dispatch.
type ReportRunnerFailureArgs struct {
	RunID        string
	StageID      string
	MCPToken     string
	Category     string
	Reason       string
	Detail       string
	ExitCode     int
	StageAttempt string
}

// reapFailureRequestBody is the POST wire shape of the runner's terminal-failure
// self-report. expected_state is always "running" (the runner reports from
// inside its own running stage) and expected_attempt carries the attempt token.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical — options
// included — to the backend's reapFailureRequest
// (backend/internal/server/reap_failure.go), registered as the
// reap_failure_request pair in backend/internal/wirecontract. The backend types
// expected_state/expected_attempt as json.RawMessage for its absent-vs-null
// decode; the runner only ever emits strings. The marshalled body is pinned
// byte-for-byte by the shared golden testdata/wire/reap_failure_self_report.json.
type reapFailureRequestBody struct {
	Category        string `json:"category"`
	Reason          string `json:"reason"`
	Detail          string `json:"detail,omitempty"`
	ExitCode        int    `json:"exit_code,omitempty"`
	ExpectedState   string `json:"expected_state,omitempty"`
	ExpectedAttempt string `json:"expected_attempt,omitempty"`
}

// reportRunnerFailureMaxAttempts bounds ReportRunnerFailure's retry on
// transport errors and 5xx. Derived from the TERMINAL-EGRESS budget (E68.7 /
// #2897): this is the last-word reap-failure channel, so a restart-sized
// outage must be ridden out, not given up on after ~3.5s. The whole phase is
// still bounded — see terminalEgressPhaseDeadline, whose deadline this call
// SHARES with the ShipTrace whose failure triggered it, spending the reserve
// that ShipTrace's settlingEgressContext deliberately left behind.
func (c *Client) reportRunnerFailureMaxAttempts() int {
	maxRetries, _, _ := c.terminalRetryPolicy()
	return maxRetries + 1
}

// ReportRunnerFailure POSTs the runner's own terminal failure to
// /v0/runs/{run_id}/stages/{stage_id}/reap-failure bearing the run-bound MCP
// token (#3598) — the channel for failures where the signed trace upload is
// itself what failed, so the stage does not sit `running` behind a dead
// process. The backend admits a run-bound token for its OWN run only, and only
// with both expected_state and expected_attempt, evaluated inside the
// transition's own row-locked predicate.
//
// Every input is validated LOCALLY before any request: an empty StageAttempt in
// particular never dials, because the server would 400 an unanchored report.
// Reason and detail are truncated under MaxFailureReportReasonBytes so the
// 32 KiB body cap cannot 413 the last-word report. Transport errors and 5xx
// are retried up to reportRunnerFailureMaxAttempts with CAPPED doubling backoff
// on the TERMINAL-EGRESS budget — there is no later heartbeat to supersede a
// lost report — but a 4xx is returned after ONE attempt: 400/403/409 are
// terminal answers, and retrying a 409 stage_attempt_superseded would retry
// exactly what the anchor refuses. Only the attempt cap and the backoff
// schedule changed in #2897; WHICH statuses are retryable did not.
//
// The retry budget is spent against the SHARED terminal-egress deadline
// (approval condition 1 on #2897), so a ShipTrace that already burned its slice
// of the phase leaves this fallback the RESERVE rather than a fresh budget of
// its own — one outage, one ~90s bound, with the last word guaranteed a usable
// tail of it (DefaultTerminalEgressReserve).
func (c *Client) ReportRunnerFailure(ctx context.Context, args ReportRunnerFailureArgs) error {
	if args.RunID == "" || args.StageID == "" {
		return errors.New("upload: run_id and stage_id required")
	}
	if args.MCPToken == "" {
		return errors.New("upload: mcp token required")
	}
	if args.Category == "" || args.Reason == "" {
		return errors.New("upload: category and reason required")
	}
	if args.StageAttempt == "" {
		return errors.New("upload: stage attempt required (no attempt anchor)")
	}

	body, err := json.Marshal(reapFailureRequestBody{
		Category:        args.Category,
		Reason:          TruncateReason(args.Reason, MaxFailureReportReasonBytes/2),
		Detail:          TruncateReason(args.Detail, MaxFailureReportReasonBytes/2),
		ExitCode:        args.ExitCode,
		ExpectedState:   "running",
		ExpectedAttempt: args.StageAttempt,
	})
	if err != nil {
		return fmt.Errorf("upload: marshal runner failure: %w", err)
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s/stages/%s/reap-failure",
		c.BaseURL, url.PathEscape(args.RunID), url.PathEscape(args.StageID))

	_, backoff, backoffCap := c.terminalRetryPolicy()
	maxAttempts := c.reportRunnerFailureMaxAttempts()
	ctx, cancel := c.lastWordEgressContext(ctx)
	defer cancel()
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("upload: build runner failure request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+args.MCPToken)
		req.Header.Set("Accept", "application/json")

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: report runner failure: %w", err)
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			_ = resp.Body.Close()
			// The last word landed: close the phase (see
			// endTerminalEgressPhase).
			c.endTerminalEgressPhase()
			return nil
		case resp.StatusCode >= 500:
			lastErr = statusError("report runner failure", resp)
			_ = resp.Body.Close()
			continue
		default:
			err := statusError("report runner failure", resp)
			_ = resp.Body.Close()
			return err
		}
	}
	return fmt.Errorf("upload: report runner failure exhausted retries: %w", lastErr)
}

// FetchInstallationTokenArgs collects the inputs for FetchInstallationToken.
type FetchInstallationTokenArgs struct {
	RunID      string
	StageID    string
	PrivateKey ed25519.PrivateKey
}

// FetchInstallationTokenResult is the (token) tuple the backend
// echoes. v0 is just the string; v1+ may add expires_at if the
// runner ever needs to plan around it.
type FetchInstallationTokenResult struct {
	Token string `json:"token"`
}

// FetchInstallationToken POSTs an empty body to /v0/runs/{run_id}/installation-token
// and returns the App's installation token for the run's repo. Used
// by the runner's implement-stage flow so push and PR creation
// happen under the App's identity rather than the workflow's
// GITHUB_TOKEN — drops the "Allow Actions to create PRs" repo-level
// dependency from customer onboarding (E5.X / #197).
//
// Single-attempt: token issuance is cheap on the backend (cached),
// and a transient failure here should surface so the caller can
// abort the implement stage cleanly rather than racing a partial
// state. Permanent failures bubble up via ErrSignatureRejected /
// ErrNotFound.
func (c *Client) FetchInstallationToken(ctx context.Context, args FetchInstallationTokenArgs) (*FetchInstallationTokenResult, error) {
	if args.RunID == "" || args.StageID == "" {
		return nil, errors.New("upload: run_id and stage_id required")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("upload: invalid private key length")
	}

	// Empty body — the URL path's run_id is the scoping mechanism;
	// signing over the empty bytes still produces a valid signature
	// the backend can verify against the run's stored public key.
	body := []byte{}
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/runs/%s/installation-token?stage_id=%s",
		c.BaseURL,
		url.PathEscape(args.RunID),
		url.PathEscape(args.StageID),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("upload: build installation-token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", sigHex)
	req.Header.Set("Accept", "application/json")
	req.ContentLength = 0

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upload: fetch installation token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated:
		var out FetchInstallationTokenResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, fmt.Errorf("upload: decode installation-token response: %w", err)
		}
		if out.Token == "" {
			return nil, errors.New("upload: installation-token response missing token")
		}
		return &out, nil
	case http.StatusBadRequest:
		// The backend returns 400 no_installation_for_run when the run
		// row has no attributed App installation (a local / MCP run on a
		// repo with no App). Map it to ErrNoInstallation so the caller
		// can fall back to the operator's `gh` CLI token (#713). Any
		// other 400 stays opaque.
		detail := readBriefBody(resp)
		if strings.Contains(detail, "no_installation_for_run") {
			return nil, fmt.Errorf("%w: %s", ErrNoInstallation, detail)
		}
		return nil, fmt.Errorf("upload: fetch installation token: 400: %s", detail)
	case http.StatusUnauthorized:
		detail := readBriefBody(resp)
		return nil, fmt.Errorf("%w: %s", ErrSignatureRejected, detail)
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusBadGateway:
		return nil, fmt.Errorf("upload: installation-token: GitHub rejected App JWT or installation: %s", readBriefBody(resp))
	default:
		return nil, statusError("fetch installation token", resp)
	}
}

// RetryStageArgs collects the inputs for RetryStage.
type RetryStageArgs struct {
	StageID    string
	PrivateKey ed25519.PrivateKey
}

// RetryStage calls POST /v0/stages/{stage_id}/retry using the same
// Ed25519 signing-key auth as FetchInstallationToken — signs over the
// empty body to prove key possession. Single-attempt; the caller
// decides whether to surface the error as a hard failure or log and
// break the retry loop.
//
//   - 200 → nil (stage transitioned; orchestrator will dispatch)
//   - 403 → descriptive non-nil error
//   - 422 (retry_not_applicable) → ErrRetryNotApplicable sentinel
//   - 404 / 5xx → generic error via statusError
func (c *Client) RetryStage(ctx context.Context, args RetryStageArgs) error {
	if args.StageID == "" {
		return errors.New("upload: stage_id required")
	}
	if len(args.PrivateKey) != ed25519.PrivateKeySize {
		return errors.New("upload: invalid private key length")
	}

	body := []byte{}
	digest := sha256.Sum256(body)
	signature := ed25519.Sign(args.PrivateKey, digest[:])
	sigHex := hex.EncodeToString(signature)

	endpoint := fmt.Sprintf("%s/v0/stages/%s/retry",
		c.BaseURL, url.PathEscape(args.StageID))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("upload: build retry request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", sigHex)
	req.Header.Set("Accept", "application/json")
	req.ContentLength = 0

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("upload: retry stage: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusForbidden:
		detail := readBriefBody(resp)
		return fmt.Errorf("upload: retry stage: forbidden: %s", detail)
	case http.StatusUnprocessableEntity:
		return ErrRetryNotApplicable
	default:
		return statusError("retry stage", resp)
	}
}

// RunLineageComplete reports whether the run's lineage is fully terminal —
// the lineage-root run terminal AND every decomposed child terminal — by
// reading the `lineage_complete` field off GET /v0/runs/{run_id} (E22.X /
// #1137). The local-loop runner's worktree sweep calls it with a lineage
// root's run id to decide whether to reclaim that lineage's shared
// worktree.
//
// An absent `lineage_complete` field (an older backend that predates the
// signal) decodes to false, so the sweep degrades to "not reclaimable"
// and leaves the worktree in place rather than removing a possibly-live
// checkout. Single-attempt and unsigned: the run read is an anonymous GET
// on the local loop, and the sweep treats any error as best-effort (it
// logs and skips), so retrying here would only delay provisioning.
func (c *Client) RunLineageComplete(ctx context.Context, runID string) (bool, error) {
	if runID == "" {
		return false, errors.New("upload: run_id required")
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s", c.BaseURL, url.PathEscape(runID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("upload: build run request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, fmt.Errorf("upload: get run: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var out struct {
			LineageComplete *bool `json:"lineage_complete"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return false, fmt.Errorf("upload: decode run response: %w", err)
		}
		return out.LineageComplete != nil && *out.LineageComplete, nil
	case http.StatusNotFound:
		return false, ErrNotFound
	default:
		return false, statusError("get run", resp)
	}
}

// RunState reads a run's live state off GET /v0/runs/{run_id} (#2545). The
// runner's lineage-lock reclaim calls it with the run id recorded in a
// contended lockfile: only a holder whose run the backend reports CANCELLED is
// evictable, so this read is the authorizing state half of that rule (the argv
// identity check is the authorizing process half).
//
// An absent or empty `state` field returns "" with NO error, which the caller
// treats as UNKNOWN and refuses on — the same fail-closed posture as a
// transport error or a 404 (ErrNotFound). Single-attempt and unsigned, exactly
// like the adjacent RunLineageComplete: the run read is an anonymous GET on the
// local loop, and every failure mode is already a refusal, so retrying here
// would only delay the stage.
func (c *Client) RunState(ctx context.Context, runID string) (string, error) {
	if runID == "" {
		return "", errors.New("upload: run_id required")
	}

	endpoint := fmt.Sprintf("%s/v0/runs/%s", c.BaseURL, url.PathEscape(runID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("upload: build run request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload: get run: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var out struct {
			State string `json:"state"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return "", fmt.Errorf("upload: decode run response: %w", err)
		}
		return out.State, nil
	case http.StatusNotFound:
		return "", ErrNotFound
	default:
		return "", statusError("get run", resp)
	}
}

// ---- Specialist jobs (ADR-097 D2/D6, E85.9 / #4300) ----
//
// The `fishhawk-runner specialist-job` subcommand's three backend calls. They
// authenticate on the caller-supplied bearer (the runner attestation token
// FISHHAWK_RUNNER_ATTEST_TOKEN when set, else the operator bearer fishhawk-mcp
// forwards as FISHHAWK_API_TOKEN), never a run-bound token or a run signing
// key: a specialist job is not a run stage. Fetch and admission ride the SHORT
// (blip) retry budget; the completion is the job's settling upload and rides
// the TERMINAL-EGRESS budget. The job-side transport allow-list (the runner's
// specialistJobTransport) is what confines a job to exactly these routes.
//
// Result attestation (E85.15 / #4363): an admission answered to an attester
// carries a job-scoped Ed25519 private key (AttestationKey), delivered once.
// ShipSpecialistJobCompletion signs SpecialistJobResultMessage over the exact
// result body with it and sends the hex signature as X-Fishhawk-Signature, so
// the result records provenance runner_attested; a nil key ships unsigned and
// the result records bearer. Contract: docs/spec/specialist-job-v1.md
// § "Result provenance and attestation".

// Specialist-job refusals. Each is returned wrapped; assert with errors.Is.
var (
	// ErrSpecialistJobNotFound: 404 — no job with that id in the bearer's
	// account.
	ErrSpecialistJobNotFound = errors.New("upload: specialist job not found")
	// ErrSpecialistJobConflict: 409 — specialist_job_not_admissible,
	// specialist_job_already_running, specialist_job_not_running or
	// specialist_job_nonce_mismatch; the wrapped message carries the code.
	// A 409 specialist_job_not_running on a completion RETRY (after a
	// transport error) is ambiguous — the first attempt may have landed — so
	// the caller re-reads the job to tell the two apart.
	ErrSpecialistJobConflict = errors.New("upload: specialist job conflict")
	// ErrSpecialistJobRejected: a permanent 4xx (400 validation_failed, 401 —
	// including specialist_job_attestation_invalid on a signed result —, 403,
	// 413 request_too_large) — retrying the same bytes cannot succeed.
	ErrSpecialistJobRejected = errors.New("upload: specialist job request rejected")
)

// specialistJobResultPrefix domain-separates a specialist-job result
// signature; byte-identical to the backend's resultMessagePrefix
// (backend/internal/specialistjob/attestation.go).
const specialistJobResultPrefix = "fishhawk-specialist-job-result-v1\x00"

// SpecialistJobResultMessage is the digest a result attestation signs:
// sha256(prefix || jobID || 0x00 || sha256(body)), body being the EXACT
// result request body. It is the byte-identical twin of the backend's
// specialistjob.ResultMessage; both modules recompute the shared vector in
// testdata/wire/specialist_job.json result_attestation. jobID must be the
// canonical lowercase form the server renders (uuid.UUID.String()).
func SpecialistJobResultMessage(jobID string, body []byte) []byte {
	inner := sha256.Sum256(body)
	h := sha256.New()
	h.Write([]byte(specialistJobResultPrefix))
	h.Write([]byte(jobID))
	h.Write([]byte{0})
	h.Write(inner[:])
	return h.Sum(nil)
}

// SpecialistJobRequester is the server-derived requesting identity.
type SpecialistJobRequester struct {
	Seat      string `json:"seat"`
	ActorKind string `json:"actor_kind"`
	Subject   string `json:"subject"`
}

// SpecialistJobSubject is what a job is about.
type SpecialistJobSubject struct {
	RunID      string `json:"run_id,omitempty"`
	CampaignID string `json:"campaign_id,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	Repo       string `json:"repo,omitempty"`
}

// SpecialistJob is the job read shape. Inputs stays raw so each kind
// executor owns its typed decode. It never carries the execution nonce: the
// runner holds its own.
//
// CROSS-MODULE WIRE CONTRACT: decodes the backend's specialistJobResponse
// (backend/internal/server/specialist_job.go); pinned by the
// backend/internal/wirecontract manifest and testdata/wire/specialist_job.json.
type SpecialistJob struct {
	JobID             string                 `json:"job_id"`
	Kind              string                 `json:"kind"`
	State             string                 `json:"state"`
	Requester         SpecialistJobRequester `json:"requester"`
	Subject           SpecialistJobSubject   `json:"subject"`
	Inputs            json.RawMessage        `json:"inputs"`
	AdmissionGroup    string                 `json:"admission_group,omitempty"`
	Host              string                 `json:"host,omitempty"`
	Verdict           string                 `json:"verdict,omitempty"`
	Result            json.RawMessage        `json:"result,omitempty"`
	RequestedSequence int64                  `json:"requested_sequence"`
	CompletedSequence *int64                 `json:"completed_sequence,omitempty"`
	RequestedAt       time.Time              `json:"requested_at"`
	LastSeenAt        time.Time              `json:"last_seen_at"`
	StartedAt         *time.Time             `json:"started_at,omitempty"`
	CompletedAt       *time.Time             `json:"completed_at,omitempty"`
	// Provenance (completed jobs only): runner_attested or bearer.
	Provenance string `json:"provenance,omitempty"`
	// BlockingEligible is the server's ADR-089 D4 blocking eligibility
	// (true only for a runner_attested result).
	BlockingEligible bool `json:"blocking_eligible,omitempty"`
	Stale            bool `json:"stale"`
}

// SpecialistJobAdmissionRequest is the POST .../admission body. Re-POSTing
// the same nonce while admitted is the heartbeat.
//
// CROSS-MODULE WIRE CONTRACT: decoded by the backend's
// specialistJobAdmissionRequest (backend/internal/server/specialist_job.go).
type SpecialistJobAdmissionRequest struct {
	Host  string `json:"host"`
	Nonce string `json:"nonce"`
}

// SpecialistJobAdmission is the POST .../admission answer.
//
// CROSS-MODULE WIRE CONTRACT: decodes the backend's
// specialistJobAdmissionResponse (backend/internal/server/specialist_job.go).
type SpecialistJobAdmission struct {
	Admitted       bool          `json:"admitted"`
	ExecutionNonce string        `json:"execution_nonce,omitempty"`
	Position       int           `json:"position"`
	Contended      bool          `json:"contended"`
	TakenOver      bool          `json:"taken_over"`
	Job            SpecialistJob `json:"job"`
	// AttestationKey is the base64 (std) job-scoped Ed25519 private key, set
	// only on the admission that minted it (an attester's admission moving
	// the job to running), never on a heartbeat or a queue answer. Hold it in
	// memory only; never log or persist it.
	AttestationKey       string     `json:"attestation_key,omitempty"`
	AttestationExpiresAt *time.Time `json:"attestation_expires_at,omitempty"`
}

// SpecialistJobCompletion is the POST .../result body. Evidence stays raw:
// the kind executor marshals its typed evidence into it.
//
// CROSS-MODULE WIRE CONTRACT: decoded by the backend's specialistjob.Completion
// (backend/internal/specialistjob/specialistjob.go); ModeExact in the
// backend/internal/wirecontract manifest, bytes pinned by
// testdata/wire/specialist_job.json.
type SpecialistJobCompletion struct {
	SchemaVersion  string          `json:"schema_version"`
	ExecutionNonce string          `json:"execution_nonce"`
	Kind           string          `json:"kind"`
	Verdict        string          `json:"verdict"`
	Reason         string          `json:"reason,omitempty"`
	Evidence       json.RawMessage `json:"evidence,omitempty"`
	DurationMS     int64           `json:"duration_ms"`
}

func (c *Client) specialistJobEndpoint(jobID, suffix string) string {
	return c.BaseURL + "/v0/specialist-jobs/" + url.PathEscape(jobID) + suffix
}

// FetchSpecialistJob reads GET /v0/specialist-jobs/{job_id}.
func (c *Client) FetchSpecialistJob(ctx context.Context, token, jobID string) (*SpecialistJob, error) {
	var out SpecialistJob
	if err := c.doSpecialistJob(ctx, "fetch specialist job", http.MethodGet,
		c.specialistJobEndpoint(jobID, ""), token, jobID, nil, "", false, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AdmitSpecialistJob POSTs .../admission: a fresh admission, a same-nonce
// heartbeat, or a stale takeover. A queued answer (Admitted false) is not an
// error.
func (c *Client) AdmitSpecialistJob(ctx context.Context, token, jobID string, in SpecialistJobAdmissionRequest) (*SpecialistJobAdmission, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("upload: marshal specialist-job admission: %w", err)
	}
	var out SpecialistJobAdmission
	if err := c.doSpecialistJob(ctx, "admit specialist job", http.MethodPost,
		c.specialistJobEndpoint(jobID, "/admission"), token, jobID, raw, "", false, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ShipSpecialistJobCompletion POSTs .../result on the terminal-egress budget
// and returns the completed job. A non-nil key (the admission's job-scoped
// attestation key) signs SpecialistJobResultMessage over the exact body bytes
// once, and every attempt carries the hex signature as X-Fishhawk-Signature;
// a nil key ships unsigned (provenance bearer). A key of the wrong length is
// refused before any I/O (ed25519.Sign would panic on it).
func (c *Client) ShipSpecialistJobCompletion(ctx context.Context, token, jobID string, completion SpecialistJobCompletion, key ed25519.PrivateKey) (*SpecialistJob, error) {
	if key != nil && len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("upload: ship specialist-job completion: attestation key is %d bytes, want %d", len(key), ed25519.PrivateKeySize)
	}
	raw, err := json.Marshal(completion)
	if err != nil {
		return nil, fmt.Errorf("upload: marshal specialist-job completion: %w", err)
	}
	jobSigHex := ""
	if key != nil {
		jobSigHex = hex.EncodeToString(ed25519.Sign(key, SpecialistJobResultMessage(jobID, raw)))
	}
	var out SpecialistJob
	if err := c.doSpecialistJob(ctx, "ship specialist-job completion", http.MethodPost,
		c.specialistJobEndpoint(jobID, "/result"), token, jobID, raw, jobSigHex, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// doSpecialistJob is the shared bearer-authenticated round trip: network
// errors and 5xx retry (blip budget, or the terminal-egress budget when
// terminal), 2xx decodes into out, 404/409 map to their sentinels and every
// other status is permanent. A non-empty jobSigHex rides every attempt as
// X-Fishhawk-Signature.
func (c *Client) doSpecialistJob(ctx context.Context, op, method, endpoint, token, jobID string, body []byte, jobSigHex string, terminal bool, out any) error {
	switch {
	case token == "":
		return fmt.Errorf("upload: %s: bearer token required", op)
	case jobID == "":
		return fmt.Errorf("upload: %s: job id required", op)
	}
	maxRetries, backoff := c.retryPolicy()
	var backoffCap time.Duration
	if terminal {
		maxRetries, backoff, backoffCap = c.terminalRetryPolicy()
		var cancel context.CancelFunc
		ctx, cancel = c.settlingEgressContext(ctx)
		defer cancel()
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("upload: %s: %w (last error: %v)", op, ctx.Err(), lastErr)
			case <-time.After(backoff):
			}
			backoff = capBackoff(backoff, backoffCap)
		}
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
		if err != nil {
			return fmt.Errorf("upload: build %s request: %w", op, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if jobSigHex != "" {
			req.Header.Set("X-Fishhawk-Signature", jobSigHex)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("upload: %s: %w", op, err)
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
			err := json.NewDecoder(resp.Body).Decode(out)
			_ = resp.Body.Close()
			if err != nil {
				return fmt.Errorf("upload: decode %s response: %w", op, err)
			}
			if terminal {
				c.endTerminalEgressPhase()
			}
			return nil
		case resp.StatusCode == http.StatusNotFound:
			_ = resp.Body.Close()
			return fmt.Errorf("%w: %s", ErrSpecialistJobNotFound, jobID)
		case resp.StatusCode == http.StatusConflict:
			detail := readBriefBody(resp)
			_ = resp.Body.Close()
			code, ok := errorEnvelopeCode(detail)
			if !ok {
				code = detail
			}
			return fmt.Errorf("%w: %s", ErrSpecialistJobConflict, code)
		case resp.StatusCode >= 500:
			lastErr = statusError(op, resp)
			_ = resp.Body.Close()
			continue
		default:
			err := statusError(op, resp)
			_ = resp.Body.Close()
			return fmt.Errorf("%w: %v", ErrSpecialistJobRejected, err)
		}
	}
	return fmt.Errorf("upload: %s exhausted retries: %w", op, lastErr)
}
