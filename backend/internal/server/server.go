// Package server is the HTTP control plane for fishhawkd.
//
// It owns the http.Server lifecycle (Start, Shutdown), the middleware
// stack, and the route registration. Handlers are deliberately thin —
// real workflow logic lives in adjacent packages as it's added under
// epic E3 (#3).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/alerttrigger"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/configsource"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/digest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githuboidc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/modeloracle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/precedent"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/refinement"
	"github.com/kuhlman-labs/fishhawk/backend/internal/releaseevidence"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/role"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/userreport"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// PullRequestStateReader reads a pull request's live state back off the forge.
// It is the injectable seam behind the merge-observation recovery verb
// (E64.32 / #3136): the ONE method the endpoint needs, so a test can drive the
// merged / not-merged / no-SHA / no-timestamp / forge-error branches without a
// live forge.
//
// The signature deliberately mirrors mergereconciler.PRGetter, so
// *githubclient.Client already satisfies it and the production wiring is a
// fallback to cfg.GitHub rather than a new construction site.
type PullRequestStateReader interface {
	GetPullRequest(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, number int) (*forge.PullRequest, error)
}

// Config holds the values needed to construct a Server. Zero-valued
// fields fall back to safe defaults.
type Config struct {
	// Addr is the listen address (e.g. ":8080" or "127.0.0.1:0").
	Addr string

	// Logger is the structured logger used by middleware. Defaults to
	// slog.Default() when nil.
	Logger *slog.Logger

	// ShutdownTimeout caps Shutdown's wait for in-flight requests to
	// drain before forcing closure.
	ShutdownTimeout time.Duration

	// StartNonce is a per-start opaque identity token echoed by
	// GET /healthz as start_nonce; empty omits the field. scripts/dev
	// sets one per spawn so its readiness gate and down port-fallback
	// can prove the listener on the port is the daemon it started,
	// surviving OS pid reuse (#1018).
	StartNonce string

	// DBPing checks the database for GET /readyz (#5224 G7). serve.go wires
	// the pool's Ping; nil (no database configured) makes /readyz answer 503
	// not_configured. /healthz never calls it. The probe coalesces and caches
	// calls (readyz.go), so this is invoked at most once per second.
	DBPing func(context.Context) error

	// PushDispatcher delivers push notifications to the operator's
	// configured sinks (#2292). serve.go builds it from
	// pushnotify.SinksFromEnv; nil (no FISHHAWKD_NOTIFY_* configured) keeps
	// the Router on the GitHub-comment channel alone and /healthz reports
	// push_sinks: []. Reachable without a GitHub client: push is a run
	// surface, not an issue-comment surface.
	PushDispatcher *pushnotify.Dispatcher

	// FeedbackProviders reports the deployment's registered feedback-provider
	// ids for THIS server (#3628). It is a TEST-ONLY seam: production leaves it
	// nil, which falls back to the package-level registeredFeedbackProvidersFn
	// (workmgmt.RegisteredFeedback), so no production wiring changes.
	//
	// It exists because the feedback registry is a process-GLOBAL map with no
	// Unregister, so an external test package (backend/internal/integration/mcp)
	// otherwise has no way to build one server with a deterministic EMPTY
	// registry and another with a non-empty one without depending on test order.
	// Read it through Server.registeredFeedbackProviders, never directly.
	FeedbackProviders func() []string

	// RunRepo persists workflow runs and stages. Wired by the
	// /v0/runs handlers; nil leaves those handlers returning 503.
	// Tests inject in-memory fakes; production wires the Postgres
	// adapter (run.NewPostgresRepository).
	RunRepo run.Repository

	// CampaignRepo persists campaigns and campaign items (ADR-047 /
	// #1437). Wired by the /v0/campaigns handlers; nil leaves those
	// handlers returning 503, mirroring nil RunRepo. Tests inject
	// in-memory fakes; production wires the Postgres adapter
	// (campaign.NewPostgresRepository).
	CampaignRepo campaign.Repository

	// CampaignDependencyRefresh enables the monotone campaign dependency
	// refresh (E86.47 / #4358): GET /v0/campaigns/{id}/status and the item
	// start verb re-read native blocked-by links and Depends-on lines for
	// unstarted members and ADD any newly observed edge. False (the zero value)
	// makes no forge read and no write, so fake-backed tests are unaffected;
	// serve.go sets it true.
	CampaignDependencyRefresh bool

	// CampaignAutoStartRunnerKind is the runner kind the campaign driver
	// auto-starts item runs with (#4525). serve.go sets it to the
	// --auto-start-runner-kind value ONLY when the campaign driver actually
	// starts, and leaves it empty otherwise. It has two readers, both through
	// Server.campaignDriverRuns: non-empty, it lets GET
	// /v0/campaigns/{id}/status report an auto_start_refusal block for a
	// running campaign ResolveCampaignAutoStart refuses, and it makes POST
	// /v0/campaigns open a new campaign running at create (#5266) so the
	// driver starts its eligible items on its next tick. Empty (driver off,
	// and every fake-backed test) omits the block and leaves a new campaign
	// pending.
	CampaignAutoStartRunnerKind string

	// CampaignDriverWorkflowID is the workflow the campaign driver starts
	// each item run under: serve.go sets it to the
	// --campaign-driver-workflow-id value. Its reader is the advisory
	// campaign admission screen (#5267), which screens THIS workflow's
	// implement-stage forbidden_paths and reports it as
	// admission_screen.workflow_id. Empty (every fake-backed test) means
	// webhook.DefaultWorkflowID (feature_change), the flag's default.
	CampaignDriverWorkflowID string

	// SigningRepo issues + persists per-run Ed25519 keys for the
	// trace bundle signing flow. Wired by the
	// /v0/runs/{id}/signing-key handler; nil leaves it 503.
	SigningRepo signing.Repository

	// TraceStore persists agent trace bundles to S3 / RustFS. Wired
	// by the /v0/runs/{id}/trace handler; nil leaves it 503.
	TraceStore tracestore.Storage

	// DevFixtures is the dev-only seeded-fixture applier (E72.2 / #3326).
	// Non-nil REGISTERS GET/POST /v0/dev/fixtures and POST /v0/dev/sign
	// (loopback-only); nil leaves the surface absent — the mux never
	// learns the paths. Wired by fishhawkd --dev-fixtures with a database;
	// never set in production. Contract: devfixtures.go.
	DevFixtures DevFixtureApplier

	// DevStubForge is the dev-only in-process stub forge (E72.3 / #3327).
	// Non-nil REGISTERS the six loopback-only /v0/dev/forge* control
	// routes (snapshot, reset, seed/read issues, seed pulls, signed
	// in-process webhook delivery); nil leaves the surface absent — the
	// mux never learns the paths. Wired by fishhawkd --dev-stub-forge,
	// which also points GitHub / the gitlab forge at the same stub; never
	// set in production. Contract: devforge.go.
	DevStubForge *stub.Forge

	// AuditRepo writes the audit log entries that pair with every
	// state change. Wired by the trace-upload handler; nil leaves
	// it 503.
	AuditRepo audit.Repository

	// AuditFeed is the gapless repository audit feed (ADR-151 D3, #5716;
	// audit README "Repository feed") behind
	// GET /v0/repos/{owner}/{name}/watch-events. Wired from serve.go
	// beside AuditRepo; nil leaves the route 503 watch_events_unconfigured.
	AuditFeed audit.RepositoryFeedReader

	// AuditSequence is the ascending sequence-cursor system read (#6019;
	// audit README "Sequence read") behind the watch act-notice sweep
	// (watch_act_notice.go). Wired from serve.go beside AuditRepo; nil
	// leaves the sweep unstarted (a WARN), so watch act notices are then
	// delivered inline only.
	AuditSequence audit.SequenceReader

	// ApprovalRepo persists gate decisions. Wired by
	// POST /v0/stages/{id}/approvals; nil leaves it 503.
	ApprovalRepo approval.Repository

	// PrecedentIndex is the decision-index read surface GET /v0/precedent
	// ranks prior decisions from (E75.3 / #3731, ADR-082 #3728 decision (b)).
	// *decisionindex.Store satisfies it. Nil leaves the endpoint answering
	// 503 precedent_unconfigured — the same absent-not-disabled posture as
	// the calibration endpoint's nil AuditRepo — so dropping the wiring is a
	// partial rollback that needs no revert. The read is account-narrowed and
	// repo-visibility-gated inside the handler (precedent.go).
	PrecedentIndex PrecedentIndex

	// Schedules is the in-process scheduler's read seam (E79.1 / #3725):
	// GET /v0/schedules reports each scheduled workflow's cron, window,
	// next due time and last outcome from it. fishhawkd sets it to an adapter
	// over scheduler.Ticker.Snapshot ONLY when --enable-scheduler starts the
	// ticker. Nil — the default — makes the endpoint answer 200
	// enabled:false naming the switch, never 501, because "nothing is
	// scheduled here" is the answer an operator needs (schedules.go).
	Schedules ScheduleSource

	// DivergenceConfig is the E75.5 / #3733 divergence threshold (ADR-082
	// #3728 decision (d), rule 5): when a captain's decision at an
	// allow-listed gate (concern waive, concern defer, plan reject) goes
	// against clear precedent, the server records one precedent_divergence
	// entry (gate_divergence.go). NIL — the default — and a non-nil value
	// with Enabled=false are both DISABLED: nothing is evaluated, nothing is
	// recorded, and every response is byte-identical to before E75.5.
	// fishhawkd builds it from FISHHAWKD_PRECEDENT_DIVERGENCE_* and leaves it
	// disabled unless _ENABLED is set.
	DivergenceConfig *precedent.DivergenceConfig

	// DocumentDeclarations / DocumentResolver / DocumentScope are the
	// document-injection seam (E55.1 / #2242): the ONE attachment point for
	// every consumer that wants a repo-authored governance document injected
	// into an agent prompt — E55's review_conventions[] and #2234's
	// charter.path. All three are NIL in production today (no declaration
	// site exists yet), which makes injection a no-op and every served prompt
	// byte-identical to the pre-#2242 render.
	//
	// DocumentDeclarations returns the documents declared for a run/stage plus
	// the BASE REF they must be pinned against. That base ref is the security
	// input: it must name the run's base branch or a commit SHA, never the
	// run's own branch (which the agent can write). It applies to the
	// declarations on the zero repodoc.BaseSourceDeclarationSeam; a
	// declaration marked Base = repodoc.BaseSourceRunAdmission ignores it and
	// resolves only at the run's recorded runs.document_base_commit, and is
	// WITHHELD (with a named notice and a document_injection_degraded entry)
	// when the run recorded none (E55.7 / #3746). See
	// backend/internal/repodoc/README.md for where a consumer gets it.
	DocumentDeclarations func(ctx context.Context, runRow *run.Run, stage *run.Stage) ([]repodoc.Declaration, string, error)
	// DocumentResolver reads declared documents from the forge at a pinned
	// commit. Nil is inert ONLY alongside a nil DocumentDeclarations; a nil
	// resolver under a CONFIGURED declaration seam is a misconfiguration and
	// fails the prompt request closed, because serving a prompt without a
	// declared governance document is the outcome this seam exists to prevent.
	DocumentResolver *repodoc.Resolver
	// DocumentScope resolves the credential scope the document read acts
	// under. Nil means the zero scope (adequate for a forge whose credentials
	// are deployment-level, e.g. the GitLab static-token path).
	DocumentScope func(ctx context.Context, repo forge.RepoRef) (forge.CredentialScope, error)
	// DocumentBaseRef resolves the ref a declared document is pinned
	// AGAINST for this repo — the repo's base/trunk branch name or a commit
	// SHA, NEVER the run's own branch (which the agent can write). It sits
	// alongside the trio above as the fourth member of the same seam: the
	// three wire the mechanism, this one supplies the security input the
	// mechanism refuses to guess.
	//
	// The charter consumer (#2234) resolves the repository's DEFAULT BRANCH
	// through forge.Forge.GetRepository here and lets repodoc pin it to a
	// 40-hex commit before any fetch. A grooming run produces no diff and
	// owns no branch, so its trunk IS its base. A consumer attaching to
	// code-change runs (E55's review conventions) does not read this ref at
	// prompt serve: it declares Base = repodoc.BaseSourceRunAdmission and
	// resolves at runs.document_base_commit, which run admission records by
	// pinning THIS seam's ref once (captureDocumentBaseCommit, E55.7 /
	// #3746). The charter keeps its serve-time semantics until E71.2 #3242,
	// which should reuse that column rather than add a second one.
	//
	// NIL IS A REFUSAL, NOT A DEFAULT. A charter-requiring stage whose base
	// ref cannot be resolved fails the prompt request: an empty ref is read
	// by forge.FileFetcher as the repo's default branch — a mutable read —
	// which is exactly what pinning exists to prevent.
	DocumentBaseRef func(ctx context.Context, repo forge.RepoRef) (string, error)

	// IntakeGroomDeadline is a TEST SEAM: the budget the intake-groom hook
	// (backend/internal/server/intake_hook.go, #2239 / #2827) derives its own
	// child context with.
	//
	// A ZERO VALUE MEANS "USE THE DEFAULT". The shipped default is
	// intakegroom.DefaultDeadline and this change does not move it, so every
	// existing construction site — none of which sets this field — keeps
	// today's behaviour with no edit. The default is resolved at the READ
	// site, so exactly one place knows it.
	//
	// It exists because the hook spends its budget on two CONCURRENT forge
	// reads whose relative timings are what the tests discriminate on, and a
	// wall-clock test cannot hold its ratios against a shipped constant it
	// cannot scale with (AGENTS.md / #1984). Production wires it nowhere.
	IntakeGroomDeadline time.Duration

	// IssueSetResolutionBudget bounds the no-epic campaign source's issue-set
	// dependency resolution (E54.59 / #3113) — the per-item forge round-trips a
	// full ratified grooming order costs. fishhawkd wires it from
	// --issue-set-resolution-budget / FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET.
	//
	// A NON-POSITIVE VALUE MEANS "USE THE DEFAULT"
	// (DefaultIssueSetResolutionBudget), so every existing construction site —
	// none of which sets this field — keeps today's behaviour with no edit.
	//
	// A value ABOVE MaxIssueSetResolutionBudget is CLAMPED to that maximum at
	// the read site (issueSetResolutionBudget, campaigns.go). The clamp is not
	// a convenience: the MCP client's issue-set timeout is pinned above
	// MaxIssueSetResolutionBudget so the client is never what gives up first,
	// and that relationship must hold however this Config was built — not only
	// when it came through fishhawkd's flag handling, which additionally
	// REFUSES an over-maximum value at startup so the operator is told rather
	// than silently clamped.
	IssueSetResolutionBudget time.Duration

	// ArtifactRepo persists typed stage outputs (plans, PR refs).
	// Wired by GET /v0/stages/{id}/artifacts and
	// GET /v0/artifacts/{id}; nil leaves both 503.
	ArtifactRepo artifact.Repository

	// StageCheckRepo persists blocking-check states. Wired by GET
	// /v0/stages/{id}/checks, the GitHub check_run webhook
	// ingester, and the approval handler's gate-enforcement read
	// (#228). Nil leaves the checks endpoint at 503 and the
	// approval handler falls open (no enforcement) so v0
	// deployments without check ingestion don't refuse every
	// approve.
	StageCheckRepo stagecheck.Repository

	// Orchestrator advances a run's stages after a gate passes.
	// The approval handler calls Advance(runID) after transitioning
	// a stage to succeeded; without an orchestrator the run stalls
	// at "first stage succeeded, no next stage dispatched."
	Orchestrator *orchestrator.Orchestrator

	// GitHubWebhookSecret is the shared secret GitHub uses to
	// HMAC-sign webhook deliveries. Empty disables the
	// /webhooks/github endpoint (handler returns 503).
	GitHubWebhookSecret []byte

	// GitLabWebhookSecret is the secret token GitLab sends VERBATIM in
	// X-Gitlab-Token (no HMAC). Empty disables the /webhooks/gitlab
	// endpoint (handler returns 503). Deliberately independent of
	// GitHubWebhookSecret — a deployment can run either receiver alone.
	GitLabWebhookSecret []byte

	// WebhookDeliveries dedups webhook deliveries by their per-delivery
	// UUID across the forge retry window. Shared by BOTH receivers:
	// GitHub keys by X-GitHub-Delivery, GitLab by "gitlab:<X-Gitlab-
	// Event-UUID>" (namespaced so the two forges can't collide). nil
	// disables both /webhooks/* endpoints.
	WebhookDeliveries webhook.DeliveryStore

	// WebhookDispatcher translates accepted webhook deliveries
	// into Run records and workflow_dispatch firings. nil leaves
	// the receiver in "log + 202" mode (handy for early dev
	// against a backend that hasn't been wired to GitHub yet).
	WebhookDispatcher *webhook.Dispatcher

	// AlertSources is the parsed alert-sources file
	// (FISHHAWKD_ALERT_SOURCES_FILE) for the HMAC-authenticated
	// POST /v0/triggers/alert ingress (E35.4 / #1601, ADR-053 option A).
	// The zero value (no sources) keeps the ingress OFF: the route answers
	// 503. Each source carries its own HMAC secret (resolved from the
	// environment, never the file), target repo and auto_start switch,
	// which defaults to false. Contract: backend/internal/alerttrigger/README.md.
	AlertSources alerttrigger.Sources

	// AlertIncidents is the alert ingress's Postgres-backed dedup ledger
	// (alert_incidents, migration 0099): one incident issue per
	// (source, repo, fingerprint). Nil with AlertSources configured leaves
	// the route answering 503 — dedup is never silently skipped.
	AlertIncidents alerttrigger.Store

	// AlertReplayWindow is the alert ingress's timestamp tolerance; a
	// request signed further than this from the server clock, in either
	// direction, is refused. Non-positive means
	// alerttrigger.DefaultReplayWindow (5m). fishhawkd validates it in
	// (0, 15m] at startup.
	AlertReplayWindow time.Duration

	// AlertSpecSource fetches a repository's .fishhawk/workflows.yaml at the
	// default branch for the alert ingress's optional auto-start, which
	// ships the spec inline to StartAlertRun. fishhawkd wires the same
	// GitHub App adapter the scheduler uses. Nil leaves auto-start reporting
	// an error outcome for a source with auto_start true, while the incident
	// issue is still filed.
	AlertSpecSource AlertSpecSource

	// GitHubTokens issues per-installation tokens for backend-side
	// GitHub interactions (workflow_dispatch, fetching workflow
	// spec contents, opening PRs). nil disables anything that
	// requires acting on a customer's repo. No handler consumes
	// it directly today; the webhook dispatcher (#109) is the
	// first planned reader.
	GitHubTokens githubapp.TokenProvider

	// GitHub is the typed REST wrapper consumers use for repo
	// operations (fetching the workflow spec, firing
	// workflow_dispatch). Built on top of GitHubTokens. Nil when
	// GitHubTokens is nil.
	GitHub *githubclient.Client

	// DefaultBranch resolves a run repository's base branch from the forge
	// default_branch (#4660) — the first-round review re-run's compare base
	// and the other server-side base reads resolve through
	// resolveRunDefaultBranch over it. fishhawkd wires the GitHub client's
	// shared resolver (githubclient.Client.DefaultBranches), the SAME
	// instance the orchestrator holds. Nil stays nil — server.New derives
	// nothing — so every read refuses with resolver_unconfigured rather than
	// guessing a branch.
	DefaultBranch defaultbranch.Source

	// DeploySecretLookup resolves a webhook deploy delegate's
	// executor.delegate.secret_env at deploy dispatch (E45.57 / #3497):
	// it is handed the variable NAME from the run's committed spec and
	// returns the value plus whether it was set. Nil → os.LookupEnv over
	// fishhawkd's own process environment — the value is never in the
	// spec, only on the host that runs fishhawkd. Tests inject a
	// map-backed fake by mutating s.cfg after construction.
	DeploySecretLookup func(name string) (value string, ok bool)

	// IdentityProvider resolves an operator's forge-neutral identity:
	// device-flow verification, repository permission tier, and
	// org/team membership. Nil is tolerated — New defaults it to
	// identity.NewNoOp(), the deny-by-default provider, so an
	// OAuth-unconfigured backend fails closed rather than granting
	// access. serve.go constructs the GitHub implementation only when
	// OAuth client config is present (E39.1 / #1706). New seeds the GitHub
	// token-login entry from this provider and OAuthClientID.
	IdentityProvider identity.IdentityProvider

	// OAuthClientID is the GitHub OAuth App client_id the token-login
	// discovery endpoint (GET /v0/tokens/login) advertises so the CLI can
	// drive the device flow (E39.3 / #1708). An empty ID disables this GitHub entry.
	// Discovery returns 503 when no device provider is configured. Wired from
	// FISHHAWKD_OAUTH_CLIENT_ID in serve.go (the same client_id the
	// browser sign-in flow uses).
	OAuthClientID string

	// IdentityProviders is the forge-keyed provider set the multi-provider
	// surfaces enumerate: GET /v0/tokens/login discovery, the token mint's
	// provider selection, and any future forge-aware identity read (E66.4 /
	// #2392). Keys are identity.ProviderGitHub / identity.ProviderGitLab.
	//
	// New SEEDS the github entry from the single IdentityProvider +
	// OAuthClientID fields above, and does so STRICTLY BEFORE the
	// nil-IdentityProvider → NoOp default, so a NoOp installed by that
	// default can never enter this map. Callers never range over this map
	// directly: configuredIdentityProviders() is the single filtered
	// enumeration (binding constraint 8).
	IdentityProviders map[string]identity.IdentityProvider

	// IdentityDeviceClientIDs is the per-provider DEVICE-flow client_id
	// discovery advertises. It is the NON-Confidential application's id: the
	// CLI drives an RFC 8628 device flow with it, so advertising the
	// confidential browser-leg id would hand the CLI an id it cannot use. The
	// github entry is seeded from OAuthClientID (GitHub's single OAuth App
	// client_id already serves both legs); the gitlab entry comes from
	// FISHHAWKD_GITLAB_DEVICE_CLIENT_ID, which has NO fallback to
	// FISHHAWKD_GITLAB_OAUTH_CLIENT_ID (E66.4 / #2392, binding constraint 7).
	//
	// An entry with an empty client id is NOT configured: a provider the CLI
	// cannot drive a device flow against must not be advertised.
	IdentityDeviceClientIDs map[string]string

	// IdentityBaseURLs is the per-provider instance base URL discovery
	// advertises so the CLI can reach {base}/oauth/authorize_device and
	// {base}/oauth/token (binding condition BC2). The github entry is empty
	// in practice — the CLI knows github.com's device endpoints — while a
	// gitlab entry is REQUIRED for a device-only GitLab deployment to be
	// drivable at all, and is wired from FISHHAWKD_GITLAB_BASE_URL. It is a
	// separate map rather than an accessor on identity.IdentityProvider
	// because the provider's base URL is private and the interface carries
	// no endpoint surface.
	IdentityBaseURLs map[string]string

	// OperatorRepo is the "owner/name" repository the token-mint authz
	// gate reads the verified subject's permission tier on (E39.3 / #1708):
	// Both ordinary and dedicated login require at least
	// OperatorMinPermission. Empty leaves the mint endpoint at 503
	// tokens_unconfigured — with no repo to gate against, an OAuth mint
	// would authorize any GitHub user, so the endpoint fails closed. Wired
	// from FISHHAWKD_OPERATOR_REPO in serve.go.
	OperatorRepo string

	// OperatorMinPermission is the minimum repository permission tier a
	// verified subject must hold on OperatorRepo to mint an OAuth token
	// (E39.3 / #1708). Zero-value ("") is normalized to
	// identity.PermissionWrite in New so an unconfigured deployment still
	// gates at write rather than none (which would authorize any
	// collaborator). Wired from FISHHAWKD_OPERATOR_MIN_PERMISSION in
	// serve.go.
	OperatorMinPermission identity.Permission

	// OperatorDefaultScopes supplies ordinary login defaults and the ceiling
	// for ordinary login and cookie-created tokens. Neither can grant
	// adr:ratify. A nonempty ordinary set also enables explicit, singleton
	// adr:ratify login with a DeviceIdentityProvider and RatificationIssuer.
	// An empty effective set admits no explicit login scopes.
	OperatorDefaultScopes []string

	// OIDCVerifier authenticates GitHub Actions OIDC tokens on
	// the signing-key endpoint per `githubOIDC` in the OpenAPI
	// spec. Nil limits the endpoint to direct requests from this
	// machine; the operator opts in by wiring githuboidc.New().
	// When set, OIDCAudience MUST also be set.
	OIDCVerifier githuboidc.Verifier

	// OIDCAudience is the `aud` claim Verifier expects on tokens.
	// Customers configure their workflow's
	// `id-token: write` step to mint tokens with this audience
	// (typically the backend's external URL). Empty when
	// OIDCVerifier is nil.
	OIDCAudience string

	// APITokenRepo persists and authenticates scoped bearer
	// tokens for the CLI / UI surfaces. Wired by the
	// /v0/tokens handlers; nil leaves them returning 503 and
	// `Authorization: Bearer <fhk_…>` requests resolving to the
	// anonymous identity.
	APITokenRepo apitoken.Repository

	// MCPTokenRepo persists the short-lived per-run bearer
	// tokens runner-side Claude Code agents use to call the
	// MCP server (E19.8 / #348). Wired by the /v0/runs/{id}/
	// mcp-token handler; nil leaves the endpoint returning 503
	// and `Authorization: Bearer <fhm_…>` requests resolving to
	// the anonymous identity. The bearer-auth middleware routes
	// to apitoken or mcptoken by inspecting the prefix.
	MCPTokenRepo mcptoken.Repository

	// ScopeAmendmentRepo persists the mid-stage operator-gated
	// scope amendment requests an implement agent files while its
	// stage runs (E22.X / #961). Wired by the /v0/runs/{id}/
	// scope-amendments handlers; nil leaves them returning 503.
	ScopeAmendmentRepo scopeamendment.Repository

	// ConcernRepo persists the durable review-concern lifecycle
	// behind stable concern IDs (E22.X / #964): every plan_reviewed /
	// implement_reviewed verdict's concerns land here, fix-up routing
	// resolves concern_ids against it, and GET /v0/runs/{id} surfaces
	// the open set. Best-effort throughout — nil disables persistence
	// (the audit payload remains the authoritative record) and leaves
	// the ID-addressed fix-up path returning 503.
	ConcernRepo concern.Repository

	// HostDispatcherHeartbeatRepo persists each host dispatcher's latest
	// per-tick heartbeat, one row per (account, host) (#5489, ADR-104
	// Amendment A2). POST /v0/host-dispatchers/heartbeat writes it; the
	// campaign status awaiting block reads it, and the host-dispatch marker
	// reads the (run account, marker label) row's declared host limits
	// (ADR-094 A5, resolveHostLimits). Nil leaves the endpoint answering 503
	// not_configured, the awaiting block on its legacy classification, and
	// the marker on DefaultHostCapacity's fallback.
	HostDispatcherHeartbeatRepo dispatcherheartbeat.Repository

	// GateMerger is the forge-resolved merge seam the local auto-driver
	// endpoint (POST /v0/runs/{run_id}/auto-drive, #1700) and POST
	// /v0/runs/{run_id}/merge dispatch a delegated may_merge gate through —
	// serve.go binds a server.ForgeMerger wrapping the githubAutoMerger leaf
	// (E45.47 / #3464), which routes a github-family run through that leaf
	// byte-for-byte and any other forge family through cfg.ForgeResolver /
	// forge.Get. A nil merger keeps may_merge fail-CLOSED to observe-only,
	// byte-identical to today: the auto-drive handler passes it straight to
	// AutoDriveRunGate, whose merge arm already returns observe-only when the
	// merger is nil.
	GateMerger GitHubMerger

	// PRStateReader is the forge pull-request read seam the merge-observation
	// recovery verb (POST /v0/runs/{run_id}/record-merge-observation, E64.32 /
	// #3136) reads the live merge state through. It is the ONLY new way onto a
	// run's evidence chain, so it is the seam a test must be able to drive
	// without a live forge. Set, it OVERRIDES the whole per-forge fallback
	// ladder below (the test seam wins for every run, any forge family).
	//
	// The production fallback ladder (E64.40 / #3151) is FORGE-FAMILY-AWARE and
	// UNAMBIGUOUS:
	//   - a github-family run  -> cfg.GitHub when non-nil, else 503. It NEVER
	//     falls through to ForgeResolver or the process registry, so registry
	//     availability can never change a GitHub outcome.
	//   - a non-github-family run -> ForgeResolver(forgeID) (defaulting to
	//     forge.Get), a resolver error or nil forge yielding 503.
	// When the resolved reader is nil the endpoint returns 503 rather than
	// degrading — a verb that records forge evidence must never record evidence
	// it did not read. Same nil-means-test-seam posture as the sibling seams.
	PRStateReader PullRequestStateReader

	// RunBranchDeleter is the ref-delete seam the terminal run-branch sweep
	// (run_branch_sweep.go, E68.67 / #3562) deletes through. Set, it
	// OVERRIDES the per-forge ladder (cfg.GitHub for a github-family run,
	// ForgeResolver otherwise) for every run — the PRStateReader posture.
	// nil in production.
	RunBranchDeleter forge.RefDeleter

	// ForgeResolver is the injectable forge-registry lookup a NON-GitHub
	// forge family is resolved through. Its consumers: the
	// merge-observation verb's pull-request read (E64.40 / #3151, see
	// PRStateReader); the forge-resolved merge seam (ForgeMerger, E45.47 /
	// #3464) and forgeCompareFor's four implement-review diff sites (the
	// consolidated review, the fix-up re-review backstop, the fix-up delta
	// framing, and the cumulative evaluation); and — through the shared
	// issueOpsFor ladder, which additionally type-asserts the resolved forge
	// to forge.IssueOperations and treats a forge lacking it as nil — the
	// E50.6 split-parent auto-close watcher (E50.17 / #2900) and the prompt
	// handler's forge-neutral issue fetch (fillIssueContext, E45.42 / #3347). Nil
	// defaults to forge.Get, so production needs no serve.go wiring —
	// serve.go already registers both forges at startup. It is the seam a
	// test injects its own resolver through rather than depending on ambient
	// global registration. A github-family run or delivery NEVER reaches it
	// in any consumer — all resolve GitHub ONLY through cfg.GitHub — so
	// registry availability can never change a GitHub outcome.
	ForgeResolver func(id string) (forge.Forge, error)

	// AuthRepo persists users + sessions for the OAuth
	// sign-in flow (E4.2). Wired by the /v0/auth/* handlers; nil
	// leaves them returning 503 and cookie-bearing requests
	// resolving to the anonymous identity.
	AuthRepo auth.Repository

	// GitHubOAuth is the OAuth client wrapping GitHub's
	// authorize / token / user endpoints. Required for the
	// login + callback handlers; nil leaves both at 503.
	GitHubOAuth *auth.GitHubOAuth

	// GitLabOAuth is the OAuth client wrapping a GitLab instance's
	// authorize / token / user endpoints (E44.22 / #2109). Required for
	// the /v0/auth/gitlab/login + /callback handlers; nil leaves both at
	// 503. A GitLab sign-in threads provider="gitlab" through the
	// membership gate to the group-granularity auto-join lister.
	GitLabOAuth *auth.GitLabOAuth

	// GitHubManifest converts the one-shot `code` GitHub returns from
	// the manifest-flow redirect into App credentials. Required for
	// the manifest-flow start + callback handlers (E4.7); nil leaves
	// both at 503.
	GitHubManifest *auth.GitHubManifest

	// AuthRedirectAfterLogin is the URL the callback handler
	// redirects to on successful sign-in (typically the SPA's
	// root). Defaults to "/" when empty.
	AuthRedirectAfterLogin string

	// AuthMembership resolves which workspace account(s) admit a
	// logging-in forge user (E44.3 / ADR-057 Amendment A2). Consulted
	// by the OAuth callback BEFORE SignIn; a nil resolver denies
	// EVERY sign-in (fail closed — no session, no cookie).
	AuthMembership auth.MembershipResolver

	// AuthAccessDeniedRedirect is where the callback sends a user the
	// membership gate denied (no session is created). Defaults to
	// "/access-denied"; validated by isSafeRelativeRedirect.
	AuthAccessDeniedRedirect string

	// AccountRoles resolves a cookie-session caller's role within its
	// tenant workspace account (ADR-057 / E44.5, #1829). The account-
	// ownership middleware's write tiers consult it to bound a resolved
	// OAuth cookie: an admin role clears the destructive/admin tier, a
	// member (or NULL/unknown role) clears only the operator-decision tier.
	// Nil is the untenanted-allow posture — a deployment without a database
	// wires no reader, so the role check is skipped and only the ownership
	// check applies. Wired from account.NewStore(accountdb.New(pool)) in
	// serve.go; bearer/mcp identities never reach it (role-bounding is
	// cookie-only).
	AccountRoles AccountRoles

	// RepoVisibility is the per-identity forge repo-permission mirror behind
	// repo-scoped in-workspace visibility (ADR-057 Amendment A2, E44.10 /
	// #2071). Read paths consult it to narrow a caller's view WITHIN their
	// tenant account to the repos they hold at least `read` on at the forge.
	//
	// Nil is the untenanted-allow posture: filtering is disabled entirely and
	// every read surface behaves exactly as it did pre-#2071. That is also the
	// documented no-code-change disable switch — leave the mirror unwired (no
	// database or no identity provider) and the filter is off.
	//
	// The layering is strictly ADDITIVE: it narrows on top of the #1829
	// ownership checks and the #1830 RLS predicates and loosens neither.
	// Bearer/MCP token identities are deliberately never filtered (they are
	// bounded by ownership alone), and a workspace admin bypasses filtering
	// via the AccountRoles seam above.
	RepoVisibility RepoVisibility

	// RepoProviders resolves a repo's forge discriminator (accounts.provider
	// keyed by the repo owner) for the repo-visibility CROSS-FORGE deny: a row
	// whose forge differs from the caller's login forge is never visible, and
	// is denied with zero forge calls. Satisfied by *account.Resolver, the
	// same type the conventions loader consults.
	//
	// NIL means the cross-forge check is not wired at all: no cross-forge
	// conclusion is drawn and the mirror alone decides (a test / degraded
	// posture — in production this and RepoVisibility are wired together).
	// A WIRED resolver answering found=false means the row's forge is
	// AMBIGUOUS (owner unregistered, or registered under both forges), which
	// FAILS CLOSED: the repo is denied with a WARN and ZERO forge calls, never
	// handed to the mirror — asking the CALLER'S forge about a row from another
	// forge is exactly the cross-forge leak the deny exists to prevent. A
	// resolver ERROR fails the request closed with 503.
	RepoProviders ProviderResolver

	// GitLabInstallations resolves the registered gitlab installation for a
	// GitLab project path on POST /v0/runs (E45.46 / #3463): a `forge: gitlab`
	// run is stamped with the installation_ref (`gitlab:<project_id>`) whose
	// project_path EXACTLY equals the request's repo, and the single-run read
	// resolves the run's forge_base_url back through it. Satisfied by
	// *account.GitLabProjectResolver. NIL means no registry is wired (no
	// database): creating a gitlab run then refuses 503 gitlab_unconfigured
	// rather than minting an unattributed run the runner cannot push from.
	GitLabInstallations GitLabInstallationResolver

	// GitLabBaseURL is the deployment-level GitLab instance root
	// (FISHHAWKD_GITLAB_BASE_URL). Consulted ONLY as the forge_base_url
	// fallback on GET /v0/runs/{id} for a gitlab run whose installation row
	// carries no forge_base_url; empty leaves the field omitted so the
	// spawn-side consumer fails closed instead of targeting gitlab.com by
	// accident.
	GitLabBaseURL string

	// ExternalURL is the operator-facing root URL for the SPA, e.g.
	// `https://app.fishhawk.example.com`. Used to build links in
	// surfaces that escape the backend (today: GitHub Check Runs,
	// E4.x #231 — `details_url` on a check run points back here so a
	// reviewer who clicks the check on github.com lands in
	// Fishhawk). Empty disables those features cleanly; the
	// in-Fishhawk gates still work without it.
	ExternalURL string

	// WebDir holds the built Web UI. When set, the server answers page
	// addresses the API doesn't own with it (webui.go). Empty serves the API only.
	WebDir string

	// RoleResolver expands `@org/team` references in the workflow
	// spec to a GitHub-login allowlist and decides whether an
	// approver subject is authorized for a gate. Wired by the
	// approval handler. Nil leaves approval submissions
	// authorization-checked only by Identity (any authenticated
	// caller can approve), which is acceptable for the v0 demo
	// loop but NOT safe for production.
	RoleResolver *role.Resolver

	// PlanReviewers resolves the review-agent adapters invoked when a
	// stage's workflow spec declares agent review (ADR-027 / #955).
	// Default() is the precedence-selected adapter the bare `agent: N`
	// count form repeats; For(provider, model, reasoningEffort) resolves one
	// entry of the heterogeneous `agents` list. A nil set — or a set whose Default()
	// returns nil — means no reviewer backend is configured: agent review
	// degrades to the *_review_skipped path regardless of the spec config.
	// Production wires the serve.go adapter set; tests inject a stub.
	PlanReviewers ReviewerSet

	// PlanReviewer is the single-reviewer convenience form of PlanReviewers,
	// the shape this config had before the #955 ReviewerSet: when
	// PlanReviewers is nil and PlanReviewer is non-nil, New wraps it into a
	// set whose Default() is this reviewer. The wrapped set's For() always
	// errors — a heterogeneous `agents` list needs a real ReviewerSet — so
	// spec-declared providers degrade via the *_review_failed path rather
	// than silently routing every provider to one adapter. Ignored when
	// PlanReviewers is set.
	PlanReviewer PlanReviewer

	// ReviewBudget is the size-aware per-invocation timeout policy for plan-
	// and implement-review agent calls (#747). The server applies
	// ReviewBudget.Budget(len(promptText)) as a context deadline at each
	// review call site, so a large diff gets proportionally more wall-clock
	// while the worst case stays bounded by the Cap. A zero-value budget is
	// defaulted to planreview.DefaultReviewBudget in New. This is the single
	// place the server reads the budget policy from; serve.go wires it from
	// the FISHHAWKD_PLAN_REVIEW_TIMEOUT (Floor), FISHHAWKD_REVIEW_BUDGET_PER_KB
	// (PerKB), and FISHHAWKD_REVIEW_BUDGET_CAP (Cap) inputs.
	ReviewBudget planreview.ReviewBudget

	// ReviewGroundingDisabled is the kill switch for review grounding (#2486):
	// when true the plan- and implement-review loops never export a source tree
	// and both adapters run in their diff-only posture. serve.go sets it from
	// FISHHAWKD_REVIEW_GROUNDING. Grounding is OFF by default: #2522 bounds what a
	// grounded reviewer may read per-adapter, but the flip to on-by-default is a
	// SEPARATE operator-filed follow-up gated on a recorded operator harness run
	// passing on BOTH adapters. It lets an operator turn off the behaviour change
	// — what a grounded reviewer may read — without a rollback. The environment scrub is independent of this flag and is
	// always applied.
	ReviewGroundingDisabled bool

	// ReviewerEnvPassthrough is the operator-configured list of EXACT environment
	// variable names appended to each review adapter's scrub allow-list (#2486).
	// serve.go parses it from the comma-separated FISHHAWKD_REVIEWER_ENV_PASSTHROUGH
	// and hands it into both adapter Configs at construction — the escape hatch for
	// a Bedrock/Vertex/proxy deployment whose auth vars the minimal allow-list omits.
	ReviewerEnvPassthrough []string

	// SpendAlertMultiple is the trip threshold for the spend-anomaly
	// check (#649): the trace handler warns (spend_alert audit entry)
	// when the current hour's estimated model spend exceeds this
	// multiple of the rolling average of prior hours. Non-positive
	// values fall back to spendalert.DefaultMultiple (3x). Warn-only —
	// it never gates a run.
	SpendAlertMultiple float64

	// BudgetLocation is the IANA timezone the periodic-budget evaluator
	// (ADR-030 / #688) computes calendar period boundaries in: a weekly
	// budget resets Monday 00:00 in this zone, a monthly budget on the
	// 1st 00:00. Nil is treated as time.UTC by the trace handler's
	// checkBudgetAlerts (and by budget.PeriodRange itself). Wired from
	// FISHHAWKD_BUDGET_TIMEZONE in serve.go, which falls back to UTC on
	// an unresolvable zone name so a minimal container image's missing
	// zoneinfo never crashes startup.
	BudgetLocation *time.Location

	// BudgetLimitOverrideUSD calibrates the advisory periodic-budget signal
	// (#1371) WITHOUT editing .fishhawk/workflows.yaml — a forbidden commit
	// path for the implement stage. When > 0 it replaces the spec budget's
	// limit_usd in BOTH the display path (GET /v0/runs/{id}/budget) and the
	// alert path (checkBudgetAlerts), so the dogfood weekly limit can be set
	// to a believable reality and a normal calibrated week reads a believable
	// fraction instead of saturating at 'over'. The default 0 means "use the
	// spec limit", byte-identical to today. It is a GLOBAL override across the
	// run's advisory budgets — acceptable for v0, where the dogfood spec
	// declares exactly one. Wired from FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD in
	// serve.go.
	BudgetLimitOverrideUSD float64

	// BudgetAckMultiple and BudgetPageMultiple are the configured multiples of
	// the (possibly overridden) periodic-budget limit at which the escalating
	// tier ladder (#1371) trips its ack_required and page rungs — the input to
	// budget.Tier. Defaults: ack at 2x, page at 3x. A non-positive value, or an
	// inverted pair (page <= ack), falls back to budget.DefaultAckMultiple /
	// budget.DefaultPageMultiple inside budget.Tier, so a zero-value Config can
	// never collapse every fraction into 'page'. Wired from
	// FISHHAWKD_BUDGET_ACK_MULTIPLE / FISHHAWKD_BUDGET_PAGE_MULTIPLE in serve.go.
	BudgetAckMultiple  float64
	BudgetPageMultiple float64

	// MaxRunUSD is the per-run US-dollar spend ceiling — a global operator
	// safety rail (ADR-030 / #653) that HALTS a single run once its rolled
	// cost_usd_total (#649) reaches this figure, independent of the
	// per-workflow periodic budgets (#688). On breach the trace handler
	// cancels the run (SYSTEM actor, non-retryable) and writes a
	// run_budget_exceeded audit entry. This is a backstop distinct from a
	// per-workflow spec policy: it is operator config, not a workflow-v0
	// schema field. Non-positive (the default 0) disables the US$ tripwire.
	MaxRunUSD float64

	// MaxRunTokens is the per-run token ceiling, the token-dimension twin of
	// MaxRunUSD (ADR-030 / #653). Compared against the run's cumulative
	// input+output tokens summed from its cost_recorded audit ledger (there
	// is no dedicated runs column for it). Non-positive (the default 0)
	// disables the token tripwire. When both ceilings are set and both are
	// breached, US$ is reported as the breached dimension.
	MaxRunTokens int64

	// MaxParallelChildren is the global default cap on how many decomposed
	// child runs may dispatch concurrently for a single run (E24.6 / #1146).
	// It is the fall-through default behind the per-workflow
	// decomposition.max_parallel knob (the knob wins when > 0; see
	// spec.Workflow.EffectiveMaxParallel). 0 (the default) = unlimited.
	// Wired from FISHHAWKD_MAX_PARALLEL_CHILDREN in serve.go onto the
	// orchestrator, which resolves and surfaces the effective cap;
	// concurrency enforcement that consumes it lands in E24.3 (#1143).
	MaxParallelChildren int

	// ImplementModelDefault is the deployment-configured default implement
	// model — the lowest rung of the implement-model resolution ladder
	// (resolveImplementModel). Empty (the default) means "no deployment
	// default": with no spec executor.model, no plan model_recommendation, and
	// no operator override, the resolved model is empty and the runner spawns
	// the implement agent on the adapter's built-in default exactly as today
	// (byte-for-byte). Wired from FISHHAWKD_IMPLEMENT_MODEL_DEFAULT in serve.go.
	ImplementModelDefault string

	// ImplementAllowedModels is the per-adapter allowed-model policy
	// (AllowedModels) the approval gate validates the RESOLVED implement model
	// against (#1013). A nil/empty policy — or an adapter with no configured
	// set — fails OPEN (any model accepted, byte-identical to today). Wired
	// from FISHHAWKD_IMPLEMENT_ALLOWED_MODELS in serve.go via ParseAllowedModels.
	ImplementAllowedModels AllowedModels

	// PlanAllowedModels is the per-adapter allowed-model policy the approval
	// gate validates the RESOLVED plan model against (#1416), the plan-stage
	// parity of ImplementAllowedModels. The gate keys it by the plan stage's
	// executor.agent adapter. A nil/empty policy — or an adapter with no
	// configured set — fails OPEN (any model accepted, byte-identical to today).
	// Wired from FISHHAWKD_PLAN_ALLOWED_MODELS in serve.go via ParseAllowedModels.
	PlanAllowedModels AllowedModels

	// ReviewAllowedModels is the per-adapter allowed-model policy the approval
	// gate validates the RESOLVED review model against (#1416), the review-stage
	// parity of ImplementAllowedModels. The review_model override is applied to
	// the implement-stage agent reviewers, so the gate validates the resolved
	// value against each reviewer provider's allow-set. A nil/empty policy — or a
	// provider with no configured set — fails OPEN (any model accepted,
	// byte-identical to today). Wired from FISHHAWKD_REVIEW_ALLOWED_MODELS in
	// serve.go via ParseAllowedModels.
	ReviewAllowedModels AllowedModels

	// ReviewResolution is the deployment-level review-gate resolution provider
	// id (ADR-031 Phase 2), defaulting to github_merge. It selects which
	// reviewresolver.Resolver the merge-status reconciler routes through. The
	// server does NOT read this field — it is wired from
	// FISHHAWKD_REVIEW_RESOLUTION in serve.go, which selects the provider via
	// reviewresolver.Select and passes it as mergereconciler.Ticker.Resolver.
	// The server's own resolution code paths (ResolveReviewFromPollState) are
	// unchanged; succeeded still means a verified GitHub merge.
	ReviewResolution string

	// RefinementRepo persists refinement drafts + decisions behind the E34.2
	// preview + approval gate (ADR-052 / #1593). Wired by the
	// /v0/refinement/sessions handlers; nil leaves ALL four routes returning
	// 503, mirroring nil CampaignRepo. Tests inject the Postgres adapter over
	// pgtest; production wires refinement.NewPostgresRepository.
	RefinementRepo refinement.Repository

	// RefinementDrafter runs the E34.1 drafting agent for a brief. Only the
	// agent-backed arms (create-session, brief-amendment) need it; nil disables
	// ONLY those with 503 refinement_drafting_unavailable while GET / direct
	// edit / decision keep working against RefinementRepo. Satisfied
	// structurally by *refinement.Drafter; nil in a deployment with no local
	// claude adapter configured.
	RefinementDrafter RefinementDrafter

	// DigestStore reads the chain for the "since you last looked" digest and
	// persists per-captain read watermarks (E75.6 / #3734, migration 0089).
	// DigestIndex is the decision_index read surface the digest's merges and
	// waivers_and_deferrals sections and its unindexed-decision gaps come from.
	// Both are wired from serve.go next to decisionindex.NewStore(pool); either
	// nil degrades GET /v0/digest and POST /v0/digest/mark-read to 501
	// digest_unconfigured rather than panicking.
	DigestStore *digest.Store
	DigestIndex digest.IndexReader

	// CaptainStore is the captain record's serialization domain and lock-free
	// read (E76.2 / #3765, ADR-083 #3751): GET /v0/captain and the five POST
	// /v0/captain/{offer,withdraw,accept,relinquish,claim} verbs. Wired from
	// serve.go next to digest.NewStore(pool); nil degrades all six routes to
	// 501 captain_unconfigured rather than panicking.
	//
	// The handover brief (E76.4 / #3767, GET /v0/handover-brief and the
	// offer-time brief_hash) takes NO field of its own: it composes over
	// DigestStore + DigestIndex + CaptainStore (required — any nil answers 501
	// handover_brief_unconfigured, and at offer time records
	// brief_unavailable) and CampaignRepo + RunRepo (optional — nil degrades
	// in_flight, and a nil RunRepo degrades delegation_in_force, whose view is
	// projected from the newest run's cached spec).
	CaptainStore *captain.Store

	// AllStopStore is the repository all stop record (ADR-151 D5, E116.1 /
	// #5710; repository_all_stop.go, backend/internal/allstop): the
	// admission read every admission point enforces and the record the
	// /v0/all-stop verbs append to. Wired from serve.go next to CaptainStore
	// (allstop.NewStore(pool)); nil is inert: no stop binds, no admission
	// point refuses on it and the status reads carry no all_stop block.
	AllStopStore AllStopStore

	// CharterLeases gates watch release only. Until ADR-101 lease storage
	// ships, nil skips the locked lease read. Before enabling publication, require an
	// authoritative reader on every replica and fail closed if absent.
	CharterLeases CharterLeaseReader

	// WatchSeatRepo is the officer-of-the-watch seat store (ADR-151 D1/D2,
	// E116.2 / #5711; watch_seat_identity.go). Wired from serve.go; nil
	// refuses every watch token 503 watch_seat_unverifiable.
	WatchSeatRepo watchseat.Repository

	// WatchAllStopMaxExpiry bounds how far ahead an officer-of-the-watch
	// repository all stop may set expires_at (ADR-151 D5, #6185): a watch
	// engage beyond it is REFUSED 400 watch_all_stop_expiry_too_far, never
	// clamped (Captain D23 A). The zero value is allstop.DefaultWatchMaxExpiry
	// (embedders, tests); a negative value is passed through and refused 500
	// watch_all_stop_bound_invalid by allstop.CheckWatchExpiry (fail closed).
	// fishhawkd sets it from --watch-all-stop-max-expiry /
	// FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY. Resolved by watchAllStopMaxExpiry
	// (repository_all_stop_watch.go).
	WatchAllStopMaxExpiry time.Duration

	// UserReportCursors is the E81.1 user-report cursor store (#3771): the
	// per-repository, per-source watermark over the forge's user-report
	// feed. The comms gather (#3775 phase 4) reads it through a deferring
	// wrapper and the comms apply (phase 7) advances it. Wired from serve.go
	// next to CaptainStore (userreport.NewStore(pool)); nil leaves the comms
	// scan unwired and changes no other surface. An interface so handler
	// tests can supply an in-memory store; production is *userreport.Store.
	UserReportCursors userreport.CursorStore

	// Concurrency is the local stage concurrency slot store (#3964 /
	// ADR-087): the host-dispatch spawn marker asks it for a slot before it
	// moves a grouped host-dispatched stage to dispatched, and the stage reads
	// project its queue/holding state as the `concurrency` block. Wired from
	// serve.go next to RunRepo; nil keeps today's marker byte-identical (a
	// bare CAS, no queue, no block). See stage_concurrency.go and
	// backend/internal/concurrency/README.md.
	Concurrency concurrency.Store

	// DefaultHostCapacity is fishhawkd's --default-host-capacity /
	// FISHHAWKD_DEFAULT_HOST_CAPACITY (ADR-094 Amendment A5 item 2(b)): the
	// limit of host:<host>:capacity when no FRESH dispatcher heartbeat for the
	// run's exact account and the marker's label declares a valid
	// host_capacity. 0 means unset, and a value outside
	// 1..concurrency.MaxLimit is treated as unset (fishhawkd refuses one at
	// start-up; this is defence in depth), so the ladder falls to
	// concurrency.DefaultHostCapacity. See resolveHostLimits.
	DefaultHostCapacity int

	// DefaultHostImplementLimit is fishhawkd's --default-host-implement-limit /
	// FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT (ADR-154 D2): the host value for
	// local-implement:<host> when no FRESH dispatcher heartbeat for the run's
	// exact account and the marker's label declares a valid
	// host_implement_limit. It caps the spec value as min(spec value, host
	// value) and never raises it. 0 means unset, and a value outside
	// 1..concurrency.MaxLimit is treated as unset (fishhawkd refuses one at
	// start-up; this is defence in depth), so the spec value governs. See
	// resolveHostLimits.
	DefaultHostImplementLimit int

	// DefaultHostGroupLimits is fishhawkd's repeatable
	// --default-host-group-limit <name>=<n> / FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS
	// (ADR-094 Amendment A6 item 2(b)), keyed by host group NAME (verify for
	// local-verify:<host>, preview-target and any other <n> for
	// host:<host>:<n>): rung (b) of a host-scoped group's governing limit,
	// used when no FRESH dispatcher heartbeat for the run's exact account and
	// the marker's label declares a valid host_group_limits entry for that
	// name, applied to every label. Nil means unset, and the ladder falls to
	// the built-in 1 (concurrency.DefaultVerifyLimit for verify, the
	// host-scoped group fallback otherwise). fishhawkd refuses start-up on an
	// invalid list (hostdispatcher.ParseHostGroupLimitList); a reader
	// re-checks each entry as defence in depth.
	DefaultHostGroupLimits map[string]int

	// HostAdmissionHold is the optional, default-off INTERIM dispatch hold
	// (E85.11 / #4330): while it reads held, the host-dispatch marker
	// refuses a NEW admission — a stage at pending OR
	// awaiting_host_dispatch — with 409 host_memory_pressure and commits no
	// transition; the already-dispatched idempotent arm and every in-flight
	// stage are untouched. The hold is keyed to the host whose memory was
	// measured (Host, #5619): only a marker naming that host, or no host, is
	// refused (every marker when the measured host is unresolved), and the
	// marker parses its body whenever this is wired. Wired from serve.go only
	// under
	// --enable-ops-monitor --ops-monitor-dispatch-hold on a local deployment
	// (the same *opsmonitor.AdmissionHold the ops monitor ticker updates);
	// nil keeps the marker byte-identical. ADR-100's adaptive concurrency
	// controller absorbs it. See host_dispatch.go.
	HostAdmissionHold HostAdmissionHold

	// SpecialistJobs is the ADR-097 D2/D6 specialist-job store (E85.9 /
	// #4300) behind the /v0/specialist-jobs routes. Wired from serve.go next
	// to Concurrency (specialistjob.NewStore); nil answers every route 503
	// specialist_jobs_unconfigured and changes no other surface. See
	// specialist_job.go and backend/internal/specialistjob/README.md.
	SpecialistJobs SpecialistJobStore

	// MergeQueue is the ADR-092 held-pass queue (#4200): with it wired, a
	// base_advance or conflict_resolution merge-candidate verify pass is
	// serialized per (repository, base ref) — ONE live pass per base, the
	// rest held FIFO with no runner slot, handed off at merge. Wired from
	// serve.go next to Concurrency (mergequeue.NewPostgresStore); nil keeps
	// ADR-090's start-immediately behaviour byte-identical. See
	// merge_candidate_queue.go and backend/internal/mergequeue/README.md.
	MergeQueue mergequeue.Store

	// TrainPending is the speculative train's pending branch-deletion set
	// (ADR-150 D4, #5648): serve.go builds it, installs the production
	// InvalidationHook (NewTrainInvalidationHook) publishing into it on the
	// MergeQueue store, and passes it here so the train sweep drains it. nil:
	// New makes a private set (no hook publishes into it).
	TrainPending *TrainPendingSet

	// MergeQueueBootAt is the ADR-093 D8 boot instant (#4298): a
	// DATABASE-clock instant (mergequeue.Resumer.DatabaseNow) runServe
	// captures before the daemon can admit. The boot pump's first admission
	// per base re-claims a live admitted/advancing entry admitted before it
	// (resumeMergeCandidateQueues). Zero turns the boot re-claim off; the
	// AdmissionStaleAfter re-claim remains.
	MergeQueueBootAt time.Time

	// MergeQueueApprovalWait is ADR-112 R3's bounded head-of-line approval
	// wait (#4632): a non-approved forge-approval fold at the head of the
	// line holds it for this window, measured from the persisted
	// approval_wait_started_at on the database clock, then yields. The zero
	// value is DefaultMergeQueueApprovalWait (30 minutes). fishhawkd sets it
	// from --merge-queue-approval-wait / FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT
	// and refuses a non-positive value at startup. See merge_queue_yield.go.
	MergeQueueApprovalWait time.Duration

	// ScopeOverlapStaleAfter is the idle threshold for classifying a
	// scope-overlap entry stale/idle (#5584): a run with no activity newer
	// than this is listed but no longer counts toward scope_overlap_hold.
	// Zero or negative is DefaultScopeOverlapStaleAfter (7 days). No fishhawkd
	// flag sets it yet; tests inject it. See scope_overlap.go.
	ScopeOverlapStaleAfter time.Duration

	// MergeQueueGateWait is docs/adr/112 A3.2's per-admission-epoch
	// merge-gate window (#4780): a head of line whose required checks are
	// pending, unreported or unreadable (A3.1(b)) or whose implement-review
	// round is settling (A3.1(c)) holds the line for this window, opened at
	// its first such hold in the epoch from a persisted 3-hold budget
	// (mergequeue.Store.GateWait, database clock), then yields
	// merge_checks_pending / merge_review_pending. Zero (or non-positive) is
	// the approval wait (mergeQueueApprovalWait). fishhawkd sets it from
	// --merge-queue-gate-wait / FISHHAWKD_MERGE_QUEUE_GATE_WAIT. See
	// merge_queue_merge.go (mergeOnPassEnforceGateWait).
	MergeQueueGateWait time.Duration

	// MergeWindowWaitBound and MergeWindowOpenBound are ADR-156's operator
	// merge-window bounds (#5753, X4): a waiting window past its wait bound
	// records merge_window_wait_overdue once and keeps waiting; an in-effect
	// window past its open bound closes open_bound_expired. Both are measured
	// from stored timestamps on the database clock, every pump tick and at
	// boot, before any forge read (X7). The zero value is
	// DefaultMergeWindowWaitBound / DefaultMergeWindowOpenBound; an open
	// request's per-request override wins over both. fishhawkd sets them from
	// --merge-window-wait-bound / --merge-window-open-bound. See
	// merge_window.go.
	MergeWindowWaitBound time.Duration
	MergeWindowOpenBound time.Duration

	// AcceptanceSpecProvisionerRepos is ADR-160 D3's entitlement list (#5989):
	// the owner/name repositories whose spec-declared acceptance provisioner
	// (target.provision) this server will serve to a runner. An entry matches
	// the RUN RECORD's repo under case folding (strings.EqualFold), never spec
	// text, runner input or request data. Nil or empty entitles no repository,
	// and there is no wildcard. fishhawkd sets it from
	// --acceptance-spec-provisioner-repos /
	// FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS; a malformed entry fails
	// startup. See acceptance_provision.go.
	AcceptanceSpecProvisionerRepos []string

	// MergeCandidateTransfer is the ADR-096 verdict-transfer switch (E87.2 /
	// #4293): off | shadow | enforce plus the classifier. The ZERO VALUE is
	// off, so an in-process server is unchanged; fishhawkd defaults shadow
	// (ADR-098 D3). See merge_candidate_transfer.go.
	MergeCandidateTransfer MergeCandidateTransferConfig

	// CrewMailbox is the crew-message domain layer (E77.3 / #3737, ADR-081
	// #3727 D4) behind the five /v0/crew-messages routes: sends and
	// dispositions append to the chain through it, and reads go through
	// CrewMailbox.Store(). Concrete, mirroring CaptainStore — the layer is
	// chain-authoritative and Postgres-only. Wired from serve.go's pool block;
	// nil (the documented partial rollback) answers every crew-message route
	// 503 crew_message_unconfigured and changes no other surface.
	CrewMailbox *crewmessage.Mailbox
	// CrewResponders is the CLOSED role -> responder registry the synchronous
	// consult round trip resolves a response_required consult's recipient
	// through (E77.5 / #3739, crew_consult.go). Built by
	// NewCrewResponderRegistry, which refuses an implementer or unknown role.
	// The zero value is the empty registry, under which every consult fails
	// the send 422 crew_responder_unavailable before anything is appended.
	// Production is NO LONGER that value: since E77.8 (#3742) serve.go's
	// crewResponderRegistry registers the deterministic historian, and only
	// the historian — every other role still misses.
	CrewResponders CrewResponderRegistry
	// DelegationConfirmStore is delegation confirmation on handover (E76.5 /
	// #3768, ADR-083 #3751 rule 7): GET .../delegation/confirmation and the
	// POST .../delegation/{confirm,lower} verbs, plus the confirmation block
	// on GET .../delegation. Wired from serve.go next to CaptainStore
	// (delegationconfirm.NewStore(pool)); nil degrades the three routes to 501
	// delegation_confirm_unconfigured and OMITS the delegation read's block
	// rather than reporting a false confirmed. An interface so handler tests
	// can supply an in-memory fold; production is *delegationconfirm.Store.
	DelegationConfirmStore DelegationConfirmStore

	// ModelOracle is the snapshot seam the model-id validity layer (#1339)
	// queries to decide whether a model named in a workflow spec is a real,
	// currently-served model. Nil is treated as fail-open by every consumer
	// (ValidateModels at submit, checkModelValidityGate at the plan/fixup
	// gates), so existing zero-Config tests are unaffected. serve.go wires
	// modeloracle.NewNoData() — ok=false for every provider — so production is
	// accept-with-warning today and becomes live the moment #1335 wires a real
	// /v1/models snapshot, with zero validation-code change.
	ModelOracle modeloracle.ModelOracle

	// ProcessStart overrides the in-memory boot marker New stamps on the
	// Server (default time.Now()). It is the reference the startup
	// ReconcileOrphanedReviews (#1781) compares audit timestamps against to
	// tell a prior-process dispatch (predates the marker) from a review this
	// process legitimately still has in flight. Zero uses time.Now(); tests
	// inject a fixed instant to exercise the boot-marker gate deterministically.
	ProcessStart time.Time

	// HandoffSecret is the HMAC key this cell shares with the directory
	// plane (ADR-062, E44.7 / #1831). EMPTY disables the region-pin surface:
	// a routed request that carries a handoff is then REFUSED with 503, not
	// served as though the handoff were absent. Requests carrying no fh_*
	// parameters are unaffected either way, so a single-cell deployment
	// behaves identically before and after.
	HandoffSecret string

	// MCPRoute controls the bearer-authenticated MCP surface mounted at
	// POST/GET/DELETE /mcp (ADR-076 slice 2, #2390). "on" (the zero value
	// normalizes to on) serves it; "off" makes all three methods answer 404
	// and is the operator's explicit opt-out for a deployment that binds a
	// non-loopback address on purpose. Wired from --mcp-route /
	// FISHHAWKD_MCP_ROUTE in serve.go, which rejects any other value at
	// startup rather than degrading silently.
	MCPRoute string

	// MCPSelfURL is the base URL the per-request MCP tool client calls back
	// on. It is an EMBEDDER/TEST SEAM WITH NO CLI FLAG: production always
	// leaves it empty and takes the value derived from the already-loopback-
	// validated listener, so no operator-settable knob can aim the loopback
	// round-trip — and every caller's raw bearer — off-host. An httptest
	// server picks its own port, which is the case this exists for. When it
	// IS set it goes through the same loopback predicate as the listener and
	// is rewritten to the resolved loopback IP; a non-loopback value refuses
	// the route with 503 rather than forwarding the bearer. An https URL
	// naming a HOSTNAME is refused for the same reason at the same moment:
	// the rewrite would leave TLS negotiating against a certificate issued
	// for a name the dialled IP literal does not carry, so it would validate
	// at construction and fail every tool call in the handshake.
	MCPSelfURL string

	// MCPServerFactory builds the per-request MCP tool server the /mcp route
	// serves (ADR-076 / #2390). REQUIRED to enable the route: nil leaves it
	// answering 503 mcp_route_misconfigured, because there is no tool registry
	// to serve. serve.go wires mcpserver.NewServer; the indirection exists
	// because a direct import would close an import cycle in mcpserver's own
	// test binary — see the MCPServerFactory doc comment in mcproute.go.
	MCPServerFactory MCPServerFactory

	// mcpLookupIP is the DNS seam resolveMCPRouteState uses to classify a
	// hostname listen address / self URL. Unexported so only this package's
	// tests can inject it; nil means net.LookupIP.
	mcpLookupIP func(string) ([]net.IP, error)

	// RegionPinner stamps accounts.home_region from a verified handoff. Nil,
	// or a pinner whose cell region is unset, disables the pin surface on the
	// same fail-closed terms as an empty HandoffSecret. Constructed by
	// serve.go only when BOTH FISHHAWKD_HOME_REGION and FISHHAWKD_HANDOFF_
	// SECRET are set.
	RegionPinner *account.RegionPinner

	// SingleTenantProfile is the deployment's configured single-tenant profile
	// (ADR-057 Mode 1), threaded from the FISHHAWKD_SINGLE_TENANT_* flags in
	// serve.go so the login gate can NAME it in the no-admitting-account denial
	// log (#2468). It is DIAGNOSTIC ONLY: read on that single denial branch and
	// NOWHERE ELSE. It is NEVER an admission input, never consulted by the
	// membership resolver, and never reaches the /access-denied redirect, its
	// reason code, or the rendered page. Admission remains exactly
	// s.cfg.AuthMembership.ResolveAccounts(...). A zero value means "no
	// single-tenant profile configured" (the hosted multi-tenant posture);
	// emptiness is decided by SingleTenantConfig.Enabled(), the same predicate
	// account.EnsureSingleTenantAccount consults, so the diagnostic and the
	// bootstrap agree on "configured" by construction.
	SingleTenantProfile account.SingleTenantConfig

	// OAuthASIssuer is the RFC 8414 issuer this deployment's OAuth 2.1
	// authorization server (ADR-076 slice 3, #2436) advertises, e.g.
	// https://as.example. EMPTY leaves the AS DISABLED — all four OAuth routes
	// answer 503 oauth_as_unconfigured and no metadata document is served. A
	// non-empty value that oauthas.ParseIssuer rejects (non-https, empty host,
	// query, fragment, userinfo) resolves the AS to MISCONFIGURED at New().
	// ParseIssuer does NOT reject a path (it trims only a trailing slash); the
	// origin-only guard lives in serve.go's resolveOAuthIssuer, so an embedder
	// wiring Config directly is responsible for passing an origin-only issuer.
	// Wired from FISHHAWKD_OAUTH_ISSUER in serve.go, which refuses to start on
	// a bad value rather than degrading silently.
	OAuthASIssuer string

	// OAuthASResource is the RFC 8707 resource identifier this AS mints token
	// audiences for. Empty defaults to <issuer>/mcp. A non-empty but
	// unparseable value resolves the AS to MISCONFIGURED. Wired from
	// FISHHAWKD_OAUTH_RESOURCE in serve.go.
	OAuthASResource string

	// OAuthStore persists the AS credentials (client registrations,
	// authorization codes, access + refresh tokens). REQUIRED to enable the
	// AS: nil with an issuer configured resolves to MISCONFIGURED. Wired from
	// oauthstore.NewPostgresRepository in serve.go.
	OAuthStore oauthstore.Repository

	// OAuthCIMDFetcher fetches and validates client-id metadata documents on a
	// store miss. REQUIRED to enable the AS (FIX 2, #2436): nil with an issuer
	// configured resolves to MISCONFIGURED, so a server that cannot fetch CIMD
	// can never advertise client_id_metadata_document_supported. serve.go
	// always constructs one long-lived *oauthas.Fetcher when an issuer is set,
	// making the nil-fetcher state unreachable in production.
	OAuthCIMDFetcher *oauthas.Fetcher

	// OAuthCodeTTL / OAuthAccessTokenTTL / OAuthRefreshTokenTTL bound the
	// lifetimes of minted authorization codes, access tokens and refresh
	// tokens. Zero applies the defaults (60s / 1h / 336h). Wired from the
	// --oauth-*-ttl flags in serve.go.
	OAuthCodeTTL         time.Duration
	OAuthAccessTokenTTL  time.Duration
	OAuthRefreshTokenTTL time.Duration

	// OAuthCIMDRateBurst / OAuthCIMDRateInterval bound the PER-SOURCE CIMD
	// outbound-fetch limiter (ADR-076 / #2441): a source address may burst
	// OAuthCIMDRateBurst store-miss client resolutions and then regains one
	// token per OAuthCIMDRateInterval. OAuthCIMDGlobalRateBurst /
	// OAuthCIMDGlobalRateInterval are the GLOBAL twin — the ceiling that bounds
	// total outbound fetch rate when an attacker rotates across a /64, defeating
	// the per-source bucket alone. Zero/negative resolves to the documented
	// defaults (5 / 10s per source; 30 / 1s global) — NEVER unbounded. There is
	// deliberately NO off switch: like the CIMD cache bound, an operator-disable
	// knob would reintroduce the unbounded case a config typo could reach. Wired
	// from the --oauth-cimd-rate-* flags in serve.go.
	OAuthCIMDRateBurst          int
	OAuthCIMDRateInterval       time.Duration
	OAuthCIMDGlobalRateBurst    int
	OAuthCIMDGlobalRateInterval time.Duration

	// OAuthASRequireLoopback is the code-enforced (default-off) loopback gate
	// for the OAuth AS (ADR-076 / #2441): when true, all four OAuth routes answer
	// 403 oauth_as_loopback_only if the listener is not loopback. DEFAULT OFF is
	// a scope decision, not an oversight — an on-by-default gate would silently
	// 403 the #2439 / #1642 / #2032 live walks that need a public bind. The
	// limiter above is what protects an operator who has NOT thrown this switch;
	// the README's interim loopback obligation is the operational control. Wired
	// from --oauth-require-loopback / FISHHAWKD_OAUTH_REQUIRE_LOOPBACK in serve.go.
	OAuthASRequireLoopback bool

	// CaptainRequestRetirer is the captain-request evaluator's merge-evidence
	// hook (ADR-159 D4 run_merged; #5935). writePRMergedAudit,
	// writePostMergeObservedAudit and appendMergeObservation call it after each
	// SUCCESSFUL append. nil disables the hook; the evaluator's sweep still
	// retires within one SweepInterval. Wired in serve.go from the one
	// captainrequest.Evaluator. See captain_request_hooks.go.
	CaptainRequestRetirer MergeEvidenceRetirer
	// CaptainRequestDesk serves the six ADR-159 captain-request routes
	// (#5934, captain_request*.go): raise, list, read, answer, withdraw and
	// dismiss. nil answers 503 captain_requests_unconfigured on all six.
	// Wired in serve.go from the ONE captainRequestDesk the evaluator above
	// shares, so a route-closed request fires the request_closed cascade.
	CaptainRequestDesk *captainrequest.Desk
	// ConfigSources is the deprecated-configuration registry (ADR-161 D6,
	// #5996) the trace ingest reads to synthesize an unreported demand source
	// for a registered runner field the runner did not report. Nil means
	// configsource.Default(), the shipped table; a test injects its own.
	ConfigSources *configsource.Registry
}

// DefaultMergeWindowWaitBound and DefaultMergeWindowOpenBound are ADR-156's
// built-in merge-window bounds when Config.MergeWindowWaitBound /
// Config.MergeWindowOpenBound are zero (#5753, X4).
const (
	DefaultMergeWindowWaitBound = 30 * time.Minute
	DefaultMergeWindowOpenBound = 15 * time.Minute
)

// mergeWindowWaitBound and mergeWindowOpenBound resolve the configured
// default bounds: the Config value when positive, else the built-in default.
// An open request's per-request override is applied on top by its handler.
func (s *Server) mergeWindowWaitBound() time.Duration {
	if s.cfg.MergeWindowWaitBound > 0 {
		return s.cfg.MergeWindowWaitBound
	}
	return DefaultMergeWindowWaitBound
}

func (s *Server) mergeWindowOpenBound() time.Duration {
	if s.cfg.MergeWindowOpenBound > 0 {
		return s.cfg.MergeWindowOpenBound
	}
	return DefaultMergeWindowOpenBound
}

// Server wraps an http.Server with the routes and middleware stack
// that make up fishhawkd's API surface.
type Server struct {
	cfg  Config
	http *http.Server

	// watchCaptainRead is the watch seat's captain-record seam (ADR-151 D1,
	// watch_seat_identity.go), defaulted from cfg.CaptainStore in New.
	watchCaptainRead watchCaptainReader

	// readRepoRule reads the workflow file at the head of the repository's
	// default branch and names the forge host that supplied it
	// (repo_rule.go). New binds it to fetchRepoRule; tests substitute it.
	readRepoRule func(ctx context.Context, repo string) (content []byte, host string, err error)

	// promptIssueGetterOverride lets tests substitute a stub for
	// the GitHub issue lookup the prompt handler depends on without
	// standing up a fake api.github.com. nil in production; the
	// handler then resolves through cfg.GitHub.
	promptIssueGetterOverride issueGetter

	// releaseNotesResolverOverride lets the release-notes endpoint tests
	// substitute a fake releaseevidence.MergedPRResolver so the
	// preview/persist path runs offline (assembler -> renderer -> HTTP)
	// without a live GitHub commit walk. nil in production; the handler
	// then builds a releaseevidence.GitHubResolver from cfg.GitHub + the
	// resolved installation. Mirrors promptIssueGetterOverride exactly.
	releaseNotesResolverOverride releaseevidence.MergedPRResolver

	// releasePublisherOverride lets the release-publish endpoint tests
	// substitute a fake releasePublisher so the publish path runs offline
	// (artifact load -> GitHub round-trip -> audit append) without a live
	// GitHub Release. nil in production; the handler then resolves through
	// cfg.GitHub, which satisfies the releasePublisher interface. Mirrors
	// releaseNotesResolverOverride exactly.
	releasePublisherOverride releasePublisher

	// crewConsultSinkOverride lets the crew-consult tests substitute a
	// fault-injecting crewConsultSink so the dispatcher's two
	// mailbox-dependent branches run offline (E77.14 / #3876): the
	// answered-but-not-disposed pairing (a RECORDED reply with a FAILING
	// disposition, which no real mailbox yields on demand) and
	// expireCrewConsult's tolerance ladder (a chosen Dispose error class).
	// Test-only: production is ALWAYS nil, so (*Server).crewConsultSink
	// returns serverCrewConsultSink, a pass-through. Mirrors
	// releasePublisherOverride exactly.
	crewConsultSinkOverride crewConsultSink

	// promoteAuditAppendOverride lets the stage-concurrency promote tests
	// inject an audit-append failure INSIDE the promotion transaction (#4191),
	// which no real chain yields on demand, to pin that a failed append rolls
	// the promotion back. Test-only: production is ALWAYS nil, so
	// (*Server).promoteAuditAppend returns audit.AppendChainedTx. Mirrors
	// crewConsultSinkOverride.
	promoteAuditAppendOverride promoteAuditAppender

	// auditCheckPublisher posts the derived fishhawk_audit_complete
	// state to GitHub as a Check Run on every compute (#231). nil
	// when ExternalURL or GitHub aren't wired — the in-Fishhawk
	// gate enforcement still runs in that case. Built once at New;
	// concurrent Publish calls are safe.
	auditCheckPublisher *auditcheckpublisher.Publisher

	// issueNotifier posts pickup-ack and plan-ready comments back
	// to the triggering GitHub issue (#234). Typed as the
	// issuecomment.Channel seam (ADR-015 #79 option B): server.New
	// wires an issuecomment.Router fanning out to the GitHub-comment
	// channel and, when push sinks are configured, the push channel
	// (#2292). nil only when NO channel is wired (no GitHub client and no
	// push dispatcher, or no run/audit repo). Concurrent NotifyXxx calls
	// are safe.
	issueNotifier issuecomment.Channel

	// bgReviews tracks detached advisory plan/implement review
	// goroutines (#584). Advisory-mode agent review is dispatched off
	// the upload request goroutine so the response returns before the
	// reviewer finishes (decoupling the review from the runner's upload
	// client timeout). Shutdown drains this group, bounded by the
	// shutdown context, so a graceful stop doesn't strand an in-flight
	// review. Gating-mode review stays synchronous and is never tracked
	// here.
	bgReviews sync.WaitGroup

	// bgGroomingApply tracks the DETACHED on-approval grooming apply
	// (E54.77 / #3232). applyApprovedGrooming returns to the approve
	// request once the capture window is settled and the apply inputs
	// are resolved; workmgmt.ApplyGrooming then runs on a goroutine in
	// this group under its own candidate-scaled budget. Shutdown drains
	// it alongside bgReviews, bounded by the shutdown context, so a
	// wedged forge cannot block a graceful stop past the deadline.
	bgGroomingApply sync.WaitGroup

	// bgReportApply tracks every DETACHED on-approval proposal-report apply
	// started through startDetachedReportApply (report_seam.go, #4012): the
	// upkeep per-finding filing loop (#3924) today, the comms apply next.
	// Each apply returns to the approve request once its capture window is
	// settled and its inputs are resolved; the loop then runs on a goroutine
	// in this group under its own budget. Shutdown drains it alongside
	// bgGroomingApply, bounded by the shutdown context.
	bgReportApply sync.WaitGroup

	// bgUpkeepInflight tracks the DETACHED in-flight advisory pass (#3763):
	// applyApprovedUpkeep starts it once the capture window settles
	// `approved`, under its own call-site-clocked budget. Shutdown drains it
	// alongside bgReportApply, bounded by the shutdown context.
	bgUpkeepInflight sync.WaitGroup

	// bgBranchSweeps tracks the DETACHED cancel-path run-branch sweep
	// (E68.67 / #3562): handleCancelRun writes its response first and runs
	// the forge round-trips on a goroutine in this group under a bounded
	// budget. Shutdown drains it alongside bgReviews / bgGroomingApply.
	bgBranchSweeps sync.WaitGroup

	// bgHoldNotices tracks the DETACHED until_merged unsatisfiable page
	// (#4762, run_dispatch_hold_until_merged.go): a committed notice row's
	// page runs on a goroutine in this group under untilMergedPageBudget, never
	// inline on a read or marker path. Shutdown drains it alongside
	// bgBranchSweeps, bounded by the shutdown context.
	bgHoldNotices sync.WaitGroup

	// bgWatchActNotices tracks the DETACHED watch act-notice deliveries and
	// the watch act-notice sweep (#6019, watch_act_notice.go). Every Add runs
	// on the caller's goroutine before its goroutine starts. Shutdown drains
	// it beside bgHoldNotices, bounded by the shutdown context.
	bgWatchActNotices sync.WaitGroup

	// bgCampaignBoardSweeps tracks the DETACHED campaign_started board sweep
	// (#5266): the pending -> running edge moves the campaign's still-queued
	// items onto the board's Up Next column on a goroutine in this group under
	// campaignBoardSweepBudget, so neither create-open nor the first item
	// start waits on per-item board round-trips. Shutdown drains it alongside
	// bgBranchSweeps, bounded by the shutdown context.
	bgCampaignBoardSweeps sync.WaitGroup

	// bgRefinementFiling tracks the DETACHED refinement filing (#4153):
	// handleFileRefinementSession returns 202 once its synchronous gate
	// passes and runs refinement.ExecuteFilingWith on a goroutine in this
	// group under a child-count-scaled budget. Shutdown drains it alongside
	// bgBranchSweeps, bounded by the shutdown context.
	bgRefinementFiling sync.WaitGroup

	// bgSplitFiling tracks the DETACHED split-proposal child filing (#3925):
	// a plan-stage approval (and the split-filing resume verb) runs
	// fileSplitProposalChildrenFrom on a goroutine in this group under a
	// phase-count-scaled budget (splitFilingBudgetFor), so a client timeout
	// can no longer truncate it. Shutdown drains it alongside
	// bgRefinementFiling, bounded by the shutdown context.
	bgSplitFiling sync.WaitGroup
	// splitFiling is the process-local per-run single-flight registry every
	// split-filing launch claims (#3925, split_filing_detach.go). Built in New.
	splitFiling *splitFilingRegistry
	// splitFilingLaunches counts detached split-filing launches, so a test can
	// assert a refused or skipped claim launched nothing.
	splitFilingLaunches atomic.Int64
	// splitFilingPreLaunch is a TEST-ONLY seam, nil in production: when set,
	// finishApprovalAdvance calls it with the advanced plan stage after the
	// stage commit and before the split-filing launch (the commit-to-launch
	// window a concurrent resume must observe as in progress).
	splitFilingPreLaunch func(*run.Stage)

	// bgTransferShadows tracks the DETACHED shadow verdict-transfer decisions
	// (E87.2 / #4293); tests wait on it. Shutdown deliberately does not: a
	// lost shadow row is a measurement gap, never a skipped pass.
	bgTransferShadows sync.WaitGroup
	// transferSem is the one-slot classification semaphore bounding the host
	// load shadow decisions add (two tree materializations + two go list).
	transferSem chan struct{}
	// transferInputs overrides the transfer inputs resolver (tests); nil is
	// defaultMergeCandidateTransferInputs.
	transferInputs mergeCandidateTransferInputsFunc
	// bgMergeQueuePump tracks the periodic merge-candidate queue pump loop
	// (StartMergeCandidateQueuePump, #4303), the yield re-probe loop
	// (StartMergeQueueYieldReprobe) and their detached admissions and probes.
	// Shutdown drains it alongside bgRefinementFiling, bounded by the shutdown
	// context, so an admission the loop claimed before SIGTERM finishes inside
	// the drain window rather than being cut at process exit.
	bgMergeQueuePump sync.WaitGroup
	// mergeWindows is the ADR-156 operator merge-window capability New()
	// resolves once (resolveMergeWindowCapability, X8b); nil for a queue
	// store that keeps no windows. mergeWindowWiringErr is the boot refusal
	// for a store that keeps windows without an in-transaction audit append
	// on its pool (approval condition C3): Start() returns it and every
	// window guard fails closed.
	mergeWindows         *mergeWindowCapability
	mergeWindowWiringErr error
	// yieldProbeSpawnMu guards yieldProbeSpawnClosed, which Shutdown sets
	// before it drains bgMergeQueuePump: spawnMergeQueueYieldProbe adds to
	// the group only under the lock and only while it is unset, so a check_run
	// follow-up timer firing during or after the drain starts nothing the
	// drain would not wait for (docs/adr/112 A3.8, concern 548f1a65).
	yieldProbeSpawnMu     sync.Mutex
	yieldProbeSpawnClosed bool
	// mergeQueueBootAt mirrors Config.MergeQueueBootAt (ADR-093 D8).
	mergeQueueBootAt time.Time
	// mergeInFlight is the per-Server, process-local registry of runs whose
	// head-of-line queue merge THIS process has in flight (ADR-093 D8,
	// merge_queue_resume.go). A fresh Server starts empty.
	mergeInFlight *mergeInFlightRegistry
	// mergeQueueGateHolds records the re-claimed admissions the R7
	// stage-live gate is holding (entry id → admission epoch), so the
	// periodic pump re-checks the gate for them (approval condition C5).
	mergeQueueGateHolds *mergeQueueGateHoldRegistry
	// trainDepth resolves a base's effective merge-train depth (ADR-150 D1,
	// #5645, merge_queue_depth.go) through resolveTrainDepth.
	trainDepth *trainDepthResolver
	// train is the speculative train's per-Server state (#5648): the pending
	// branch-deletion set and the per-base depth-signal confirmation state.
	train *trainState
	// yieldServiced is THIS process's per-entry yield re-probe service mark
	// (sweepMergeQueueYields, ADR-112 Amendment A2.1, #4622/#4748): the
	// yield episode and age at which the sweep last probed the entry, and its
	// place in yieldServiceSeq's service order. Only the probed row's mark
	// advances; a row with no mark (or a later yielded_at) is never serviced.
	// The sweep probes the due row with the OLDEST mark first (A2.2), and
	// prunes marks only after a fully listed sweep. Lazily initialised;
	// process-local (a restart resets every mark), under yieldSweepMu.
	yieldSweepMu    sync.Mutex
	yieldServiced   map[uuid.UUID]yieldServicedMark
	yieldServiceSeq uint64

	// refinementFiling is the detached filing arm's in-process per-draft
	// single-flight guard and status store (#4153), read by the session
	// GET's filing block. Zero value ready.
	refinementFiling refinementFilingTracker

	// p95Cache memoizes implement-stage calibration p95 results keyed
	// by workflow_id so resolveImplementTimeout's per-prompt-fetch call
	// to implementCalibrationP95 doesn't run a full AuditRepo.ListAll
	// scan (plus the per-entry RunRepo.GetRun N+1) on every implement
	// prompt fetch. Best-effort: entries expire after
	// implementP95CacheTTL and a miss simply re-scans the audit log.
	// Guarded by p95CacheMu.
	//
	// p95CacheMu serializes the whole check-compute-store across ALL
	// workflow_ids, not just concurrent fetches for the same workflow —
	// a single mutex protects the one shared map. At v0 implement-fetch
	// volumes this is acceptable: it dedupes the thundering-herd scan
	// rather than harming throughput.
	p95CacheMu sync.Mutex
	p95Cache   map[string]p95CacheEntry

	// nowFunc is the clock the p95 cache uses to age out entries against
	// implementP95CacheTTL. It ALSO drives the spend-alert hour bucketing in
	// the spend path: the spendalert.Evaluate reference time and the
	// cost_recorded timestamp both read it so a test can pin evaluation and
	// seeding to one controlled instant. Defaults to time.Now; tests inject a
	// fake to drive TTL expiry without sleeping or to fix the spend-alert hour.
	nowFunc func() time.Time

	// campaignRefreshGate is the GET /status dependency refresh's per-campaign
	// single-flight + 30 s minimum-interval gate (E86.47 / #4358). It reads
	// time through nowFunc; zero value ready.
	campaignRefreshGate campaignDependencyRefreshGate

	// postMergeHeadReadBackoff is the rebase verb's post-merge PR head
	// re-read schedule (#4199). nil in production, which selects
	// defaultPostMergeHeadReadBackoff (~10s cumulative) via
	// postMergeHeadReadSchedule; tests inject timescale-scaled steps so a
	// lagging or failing stub never sleeps the production budget. No New()
	// default installs it.
	postMergeHeadReadBackoff []time.Duration

	// mergeCandidateStaleness{Mu,Cache} memoize the read-time
	// merge_candidate_staleness block (E85.4 / #4147) per run, keyed on the
	// chain-recorded head and aged against mergeCandidateStalenessTTL by
	// nowFunc. The mutex guards map access only, never a forge read; the map
	// is lazily initialized on first store and pruned of expired entries on
	// every store. Per-process and in-memory: a restart simply re-reads.
	mergeCandidateStalenessMu    sync.Mutex
	mergeCandidateStalenessCache map[uuid.UUID]mergeCandidateStalenessEntry

	// mergeCandidateStalenessReadTimeout bounds one staleness computation's
	// forge reads. Zero in production, which selects the 5s
	// defaultMergeCandidateStalenessReadTimeout; tests inject a
	// timescale-scaled value. No New() default installs it.
	mergeCandidateStalenessReadTimeout time.Duration

	// stageBudgetProbe is nil in production. When a test sets it, it is
	// invoked at the TOP of checkStageBudget — before any read or guard — so
	// the test can observe how many times the stage-budget check is EVALUATED
	// rather than only its side effect. That is what makes the raw-variant-only
	// placement (the runner POSTs a raw AND a redacted variant of the same
	// bundle, #678) a falsifiable property: moving the call outside the raw
	// guard makes this fire twice. No New() default installs it.
	stageBudgetProbe func(stageID uuid.UUID)

	// appBotIdentity{Mu,Resolved,Name,Email} memoize the GitHub App bot
	// account's git commit identity (#722). The App slug and bot user-id are
	// App-global and immutable for the process, so resolveAppBotIdentity runs
	// GetApp + GetUser at most once on SUCCESS and caches the result. A
	// failed/empty resolution is NOT cached — a transient error on the first
	// prompt fetch (e.g. that caller's context cancelled) must not permanently
	// disable dynamic attribution; it is retried on the next fetch, with the
	// runner using its hardcoded fallback meanwhile.
	appBotIdentityMu       sync.Mutex
	appBotIdentityResolved bool
	appBotIdentityName     string
	appBotIdentityEmail    string

	// appIdentityGetterOverride lets tests substitute a stub for the
	// App-identity lookups resolveAppBotIdentity depends on without an
	// httptest fake of api.github.com. nil in production; the resolver
	// then falls through to cfg.GitHub.
	appIdentityGetterOverride appIdentityGetter

	// drive emits the run_auto_advanced audit trail for drive-enabled
	// runs (#1023). Built at New from AuditRepo; nil when no audit
	// repository is wired, in which case every drive hook no-ops. The
	// hooks themselves gate on the run row's Drive flag, so the engine
	// is inert for non-drive runs.
	drive *drive.Engine

	// reviewers cancels every live reviewer and claimed supplemental pass handler
	// at shutdown; supplementalPasses is the process-local proof that a gating
	// supplemental pass is live (ADR-140 (#5047) D8). Both zero values are ready.
	reviewers          reviewerLifetime
	supplementalPasses supplementalPassOwners

	// processStart is the in-memory boot marker the startup orphaned-review
	// reconcile (#1781) compares audit timestamps against: every un-terminated
	// *_review_started with a timestamp before this instant belongs to a dead
	// prior process. Stamped once at New from Config.ProcessStart (default
	// time.Now()); never mutated after construction.
	processStart time.Time

	// mcpRoute is the /mcp route verdict, resolved ONCE at New() from the
	// immutable Config (ADR-076 / #2390). handleMCP reads it per request;
	// it is never recomputed, so no request pays a DNS lookup and a
	// resolver outage cannot intermittently flip the route to 403.
	mcpRoute mcpRouteState

	// oauthAS is the OAuth 2.1 authorization-server route verdict, resolved
	// ONCE at New() from the immutable Config (ADR-076 slice 3, #2436),
	// mirroring mcpRoute. The four OAuth handlers read it per request; it is
	// never recomputed, so a defective issuer/resource is a stable 503 rather
	// than an intermittent one.
	oauthAS oauthASState

	// oauthCIMDLimiter bounds the outbound CIMD amplification the two
	// unauthenticated OAuth AS routes expose (ADR-076 / #2441). Consulted ONLY
	// on the store-miss CIMD resolution branch, so a store-resolved client_id
	// costs nothing outbound and is never throttled. Always non-nil after New().
	oauthCIMDLimiter *oauthCIMDLimiter

	// readiness coalesces and caches the GET /readyz database ping
	// (#5224 G7). Built at New() from Config.DBPing; always non-nil after
	// New().
	readiness *readinessProbe

	// mcpHandler is the streamable-HTTP handler backing /mcp, built once
	// at New() when mcpRoute.mode is mcpRouteEnabled and nil otherwise —
	// handleMCP's ladder returns before dereferencing it in every other
	// mode. The per-request tool registry (and its bearer binding) is
	// constructed inside the handler's getServer factory, not here.
	mcpHandler http.Handler

	// reconcileRecomputeAuditComplete lets a test observe the
	// audit-complete republish ReconcileOrphanedReviews fires after healing an
	// orphaned implement review (#1781). nil in production — the reconcile then
	// calls recomputeAndPublishAuditComplete, which no-ops when ArtifactRepo /
	// GitHub aren't wired, so the republish is otherwise unobservable in a
	// minimal fake. Mirrors the other *Override test seams on this struct.
	reconcileRecomputeAuditComplete func(context.Context, uuid.UUID)

	// sequentialHighWater is the in-process allocated high-water mark per
	// (repo, numbering prefix) for sequential work-item filings (#5276); the
	// zero value is ready. It is per-Server, so each test's New(Config{}) is
	// isolated although the number locks are package-global; production runs
	// one Server per process.
	sequentialHighWater highWaterMarks
}

// soleReviewerSet adapts the Config.PlanReviewer single-reviewer convenience
// form into a ReviewerSet. For() deliberately errors: the single-reviewer
// form predates per-provider resolution, and mapping every declared provider
// to one adapter would silently misroute a heterogeneous `agents` list.
type soleReviewerSet struct{ reviewer PlanReviewer }

func (s soleReviewerSet) Default() PlanReviewer { return s.reviewer }

func (soleReviewerSet) For(provider, _ string, _ ...string) (PlanReviewer, error) {
	return nil, fmt.Errorf("reviewer provider %q is not resolvable from the single-reviewer configuration: wire Config.PlanReviewers", provider)
}

// New builds a Server. It does not start listening; call Start.
func New(cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}
	if cfg.PlanReviewers == nil && cfg.PlanReviewer != nil {
		cfg.PlanReviewers = soleReviewerSet{reviewer: cfg.PlanReviewer}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 15 * time.Second
	}
	// Default a nil identity provider to the deny-by-default NoOp so an
	// OAuth-unconfigured backend never grants access through the
	// identity surface (#1706) — and every existing server test that
	// omits the field stays green.
	//
	// ORDERING IS LOAD-BEARING (E66.4 / #2392, binding constraint 8): the
	// forge-keyed seeding below runs STRICTLY BEFORE the NoOp default and
	// only when cfg.IdentityProvider is non-nil, so the NoOp installed by
	// that default can never be seeded into IdentityProviders. This is the
	// first of two deliberately redundant layers; configuredIdentityProviders
	// independently excludes a NoOp by type, so a future refactor that moves
	// either one still leaves the other standing.
	cfg.IdentityProviders, cfg.IdentityDeviceClientIDs = seedIdentityProviderMaps(cfg)
	if cfg.IdentityProvider == nil {
		cfg.IdentityProvider = identity.NewNoOp()
	}
	// Default the mint authz minimum to write (#1708) so a deployment that
	// wires OperatorRepo but leaves the minimum unset still gates at write
	// rather than the zero-value none, which would authorize any
	// collaborator with read access.
	if cfg.OperatorMinPermission == "" {
		cfg.OperatorMinPermission = identity.PermissionWrite
	}
	// Default a zero-value review budget to the documented policy (#747) so a
	// server constructed without explicit budget config still bounds reviewer
	// invocations size-awarely rather than with a never-firing zero deadline.
	if cfg.ReviewBudget == (planreview.ReviewBudget{}) {
		cfg.ReviewBudget = planreview.DefaultReviewBudget
	}

	s := &Server{cfg: cfg, p95Cache: map[string]p95CacheEntry{}, transferSem: make(chan struct{}, 1),
		mergeQueueBootAt: cfg.MergeQueueBootAt, mergeInFlight: newMergeInFlightRegistry(),
		mergeQueueGateHolds: newMergeQueueGateHoldRegistry()}
	s.watchCaptainRead = newWatchCaptainReader(cfg.CaptainStore)
	s.readRepoRule = s.fetchRepoRule
	s.mergeWindows, s.mergeWindowWiringErr = resolveMergeWindowCapability(cfg)
	if s.mergeWindowWiringErr != nil {
		cfg.Logger.Error("fishhawkd refuses to start: operator merge-window wiring is invalid",
			slog.String("error", s.mergeWindowWiringErr.Error()))
	}
	s.logMergeCandidateTransferStartup()
	if s.nowFunc == nil {
		s.nowFunc = time.Now
	}
	// Build the CIMD limiter AFTER the nowFunc default is installed, handing it
	// a CLOSURE over s.nowFunc rather than the resolved value — a captured value
	// would ignore a test that reassigns s.nowFunc after New, which is exactly
	// how the frozen clock is injected (#2441 / binding constraint 3).
	s.oauthCIMDLimiter = newOAuthCIMDLimiter(
		func() time.Time { return s.nowFunc() },
		cfg.OAuthCIMDRateBurst, cfg.OAuthCIMDRateInterval,
		cfg.OAuthCIMDGlobalRateBurst, cfg.OAuthCIMDGlobalRateInterval,
		defaultOAuthCIMDMaxSources,
	)
	// The /readyz probe reads the clock through the same closure, so a test
	// that reassigns s.nowFunc after New drives its cache TTL.
	s.readiness = newReadinessProbe(cfg.DBPing, func() time.Time { return s.nowFunc() }, cfg.Logger)
	// The train-depth resolver (ADR-150 D1, #5645) reads the clock through the
	// same closure. cfg.GitHub is passed only when non-nil, so the resolver
	// never holds a typed-nil reader.
	var trainProtection trainProtectionReader
	if cfg.GitHub != nil {
		trainProtection = cfg.GitHub
	}
	s.trainDepth = newTrainDepthResolver(trainProtection, trainDepthStateReaderFor(cfg.MergeQueue),
		func() time.Time { return s.nowFunc() }, cfg.Logger)
	s.train = newTrainState(cfg.TrainPending)
	// Stamp the boot marker the startup orphaned-review reconcile compares
	// audit timestamps against (#1781). Default to now; a test-injected
	// Config.ProcessStart lets the boot-marker gate be exercised deterministically.
	s.processStart = cfg.ProcessStart
	if s.processStart.IsZero() {
		s.processStart = time.Now()
	}
	if cfg.AuditRepo != nil {
		s.drive = &drive.Engine{Audit: cfg.AuditRepo, Logger: cfg.Logger}
	}
	// Wire the gating consolidated-review dispatcher (#1060). The
	// orchestrator dispatches the parent's consolidated implement
	// review through the Server, which owns the review machinery.
	// serve.go constructs the orchestrator before server.New and
	// passes it in cfg; this back-reference activates the dispatch
	// (the shared pointer means serve.go's instance sees it). Without
	// it the field stays nil, the consolidated review never dispatches,
	// and slice-1's drive gate parks every fan-out parent forever.
	if cfg.Orchestrator != nil {
		cfg.Orchestrator.ConsolidatedReview = s
		// #4785: the read-only fan-in verify readiness hook that holds a
		// decomposed parent's acceptance until the consolidated head settles.
		cfg.Orchestrator.FanInVerify = s
		cfg.Orchestrator.ChildPRRecovery = s.childPRRecovery
		// #3389: completeRun's cancelled resolution (a PR closed without
		// merge cancels the review stage, then the run) reaches the same
		// dropped-retirement recorder the REST and budget cancel sinks call.
		cfg.Orchestrator.RunCancelled = s
		// #3181: the acceptance short-circuit predicates evaluate the
		// EFFECTIVE verification (operator adds/retirements applied), so an
		// operator-added drivable criterion is actually driven.
		cfg.Orchestrator.EffectiveAcceptance = s
		// E94.1 / #4692 (ADR-117 D2): every fan-in pass imports the
		// succeeded children's open HIGH/MEDIUM concerns into the parent's
		// ledger before slices_integrated is written.
		cfg.Orchestrator.SliceConcerns = s
		// #5444 (ADR-180): forge auto-merge does not run the approval fold,
		// so the publication binding reaches it through this hook.
		cfg.Orchestrator.AutoMergeHold = s
	}
	// Channels behind the Router seam (ADR-015 #79), built as a list so a
	// channel that needs no GitHub client (push, #2292) is still reachable.
	var channels []issuecomment.Channel
	if cfg.GitHub != nil {
		s.auditCheckPublisher = auditcheckpublisher.New(auditcheckpublisher.Deps{
			GitHub:      cfg.GitHub,
			Runs:        cfg.RunRepo,
			Artifacts:   cfg.ArtifactRepo,
			ExternalURL: cfg.ExternalURL,
			// #1682: the audit reader lets findHeadSHA prefer the run's
			// newest fixup_pushed head over the stale PR-open artifact head,
			// via the same auditcomplete ordering the server-side resolver
			// uses. Nil-tolerant in the publisher, but always wired here.
			Audit: cfg.AuditRepo,
			// Persistent-failure surfacing (#993): a sustained
			// CreateCheckRun failure streak / its eventual recovery
			// land as paired run-chain audit entries.
			OnDegraded:  s.auditCheckPublishDegraded,
			OnRecovered: s.auditCheckPublishRecovered,
		})
		// Wire the GitHub-comment channel behind the Router seam (ADR-015
		// #79). Guard the append on a non-nil channel so the Router never
		// carries a typed-nil channel, and a deployment with no channel at
		// all leaves s.issueNotifier a nil interface — preserving the exact
		// nil semantics approvalCommandConfigured and the trace.go guards
		// depend on. Since
		// #1787 the notifier is nil ONLY when GitHub is unwired (an empty
		// ExternalURL no longer suppresses it — comments post with link-less
		// short-ids), so this guard now hinges on the GitHub client alone.
		if ghChannel := issuecomment.New(issuecomment.Deps{
			GitHub: cfg.GitHub,
			// ForgeIssueOps routes every NON-GitHub comment family (a run
			// whose InstallationRef carries a `<scheme>:` prefix, e.g.
			// `gitlab:5`) through the shared issueOpsFor ladder so a
			// GitLab-triggered run receives the anchor / plan echo
			// (E45.52 / #3481). The github family never consults it —
			// it keeps the cfg.GitHub client path byte-for-byte.
			ForgeIssueOps: s.issueOpsFor,
			Runs:          cfg.RunRepo,
			Audit:         cfg.AuditRepo,
			ExternalURL:   cfg.ExternalURL,
			// Artifacts feeds the living anchor's plan section (#1054).
			// Without it loadAnchorPlans short-circuits and the anchor
			// renders no plan in production (#1069 regression) despite a
			// green e2e — the sibling auditcheckpublisher.New above already
			// passes the same cfg.ArtifactRepo.
			Artifacts: cfg.ArtifactRepo,
			// Captain addresses page-class pings and notes a non-captain
			// approval on the anchor (E76.3 / #3766). Nil when
			// cfg.CaptainStore is unwired, so the notifier is built exactly
			// as before.
			Captain: s.issueCommentCaptainResolver(),
		}); ghChannel != nil {
			channels = append(channels, ghChannel)
		}
	}
	// The push channel (#2292) is the second ADR-015 channel. It needs no
	// forge client, so it is appended OUTSIDE the GitHub guard and a
	// deployment without GitHub still pushes. NewPushChannel returns nil
	// without a dispatcher (or sinks); only non-nil channels are appended.
	if pushChannel := issuecomment.NewPushChannel(issuecomment.PushDeps{
		Runs:        cfg.RunRepo,
		Audit:       cfg.AuditRepo,
		ExternalURL: cfg.ExternalURL,
		Dispatcher:  cfg.PushDispatcher,
		Logger:      cfg.Logger,
	}); pushChannel != nil {
		channels = append(channels, pushChannel)
	}
	// Assign only a NON-EMPTY list, so no channel leaves s.issueNotifier a
	// nil interface (not a non-nil Router over nothing) — the exact nil
	// semantics approvalCommandConfigured and the trace.go guards depend on.
	if len(channels) > 0 {
		s.issueNotifier = issuecomment.NewRouter(channels...)
	}
	// Resolve the OAuth AS verdict FIRST (ADR-076 slice 3, #2436): the /mcp
	// route's conditional loopback lift (#2391) reads it, so it must be resolved
	// before the route. A defective issuer/resource/store/fetcher is carried as
	// the misconfigured verdict and rendered per request; New() never panics on
	// operator config.
	s.oauthAS = resolveOAuthASState(cfg, cfg.mcpLookupIP)
	// Resolve the /mcp route verdict before the mux is built (ADR-076 /
	// #2390). Doing it here rather than per request keeps the DNS lookup a
	// hostname listen address needs off the request path entirely.
	s.mcpRoute = resolveMCPRouteState(cfg, s.oauthAS, cfg.mcpLookupIP)
	if s.mcpRoute.mode == mcpRouteEnabled {
		s.mcpHandler = newMCPHandler(s.mcpRoute, cfg.MCPServerFactory, cfg.Logger)
	}
	s.splitFiling = newSplitFilingRegistry()
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.buildHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Handler returns the wrapped http.Handler. Exposed so tests can drive
// the full middleware stack without binding a port.
func (s *Server) Handler() http.Handler {
	return s.http.Handler
}

// listenAddr is the address Start binds. It is Config.Addr verbatim in
// every posture EXCEPT an enabled /mcp route, where it is that address with
// the host replaced by the loopback IP resolveMCPRouteState resolved at
// New(). Handing net.Listen the original HOSTNAME there would let the bind
// re-resolve it, so a DNS record changed between New() and Start could put
// the bare-bearer tool surface on an off-host interface the route still
// believes is loopback (ADR-033).
func (s *Server) listenAddr() string {
	if s.mcpRoute.mode == mcpRouteEnabled && s.mcpRoute.listenAddr != "" {
		return s.mcpRoute.listenAddr
	}
	return s.cfg.Addr
}

// Start begins serving on the configured address. It blocks until
// Shutdown is called or the listener errors. http.ErrServerClosed
// is reported as a clean shutdown, not an error.
//
// The listener is created explicitly rather than by ListenAndServe so the
// address actually BOUND can be checked against the /mcp route verdict
// before a request is served. Binding the pinned literal above should make
// that check unreachable; it is enforced anyway because the alternative
// failure is serving the whole bare-bearer tool surface off-host, so a
// contradiction fails closed on the entire listener rather than being served.
func (s *Server) Start() error {
	// ADR-156 approval condition C3: a merge-queue store that keeps operator
	// merge windows without an in-transaction audit append on its pool is a
	// boot refusal, never a degraded mode.
	if s.mergeWindowWiringErr != nil {
		return s.mergeWindowWiringErr
	}
	addr := s.listenAddr()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if err := verifyMCPListenerLoopback(s.mcpRoute, ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	s.cfg.Logger.Info("fishhawkd listening", slog.String("addr", ln.Addr().String()))
	if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("listen: %w", err)
	}
	return nil
}

// Shutdown gracefully drains in-flight requests, capped by
// ShutdownTimeout from the parent context. After the HTTP server
// drains, it also waits for any detached advisory review goroutines
// (#584), any detached grooming apply (E54.77 / #3232), any detached
// proposal-report apply (bgReportApply: the upkeep apply, #3924), any
// detached refinement filing (bgRefinementFiling, #4153), any detached
// split-proposal child filing (bgSplitFiling, #3925) and the periodic
// merge-candidate queue pump with any admission it is running
// (bgMergeQueuePump, #4303) to finish, bounded by the same shutdown context
// so a hung reviewer or a wedged forge can't block shutdown past the
// deadline. Before the drain it closes the check_run yield re-probe spawn
// (yieldProbeSpawnClosed), so a follow-up timer that fires during or after
// the drain starts no probe.
//
// Reviewers do not wait for that drain's end: a fixed clock cancels every live
// reviewer and claimed supplemental pass during it (reviewerShutdownDrain), and a
// bounded wait after it (reviewerShutdownGrace) lets their group kills land. A
// stopped reviewer writes no terminal row (ADR-140 (#5047) D8).
func (s *Server) Shutdown(ctx context.Context) error {
	shutdownCtx, cancel := context.WithTimeout(ctx, s.cfg.ShutdownTimeout)
	defer cancel()
	// http.Server.Shutdown does not cancel request contexts and reviewers run
	// detached, so a fixed clock cancels live reviewers during HTTP drain, early
	// enough that their process groups die inside scripts/dev's 5s SIGKILL window
	// (ADR-140 (#5047) D8). It writes no terminal row: the next boot owns the round.
	reviewerStop := time.AfterFunc(min(reviewerShutdownDrain, s.cfg.ShutdownTimeout), s.reviewers.closeAndCancel)
	defer reviewerStop.Stop()
	err := s.http.Shutdown(shutdownCtx)

	s.yieldProbeSpawnMu.Lock()
	s.yieldProbeSpawnClosed = true
	s.yieldProbeSpawnMu.Unlock()

	// Drain in-flight detached reviews and grooming applies, bounded by
	// the shutdown context. A WaitGroup can't be select-ed on directly,
	// so signal completion through a channel.
	done := make(chan struct{})
	go func() {
		s.bgReviews.Wait()
		s.bgGroomingApply.Wait()
		s.bgReportApply.Wait()
		s.bgUpkeepInflight.Wait()
		s.bgBranchSweeps.Wait()
		s.bgHoldNotices.Wait()
		s.bgWatchActNotices.Wait()
		s.bgCampaignBoardSweeps.Wait()
		s.bgRefinementFiling.Wait()
		s.bgSplitFiling.Wait()
		s.bgMergeQueuePump.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-shutdownCtx.Done():
	}

	// Do not exit before cancelled reviewers' group kills land; a reviewer
	// ignoring its context cannot hold shutdown past the grace.
	if ended, stillLive := s.reviewers.stop(reviewerShutdownGrace); s.cfg.Logger != nil && ended+stillLive > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "shutdown: stopped live reviewers",
			slog.Int("ended", ended),
			slog.Int("still_live", stillLive))
	}
	return err
}

// waitBackgroundReviews blocks until every detached advisory review
// goroutine has finished. It is the deterministic sync point tests use
// to assert on audit entries an async review writes — release the
// blocking reviewer, then call this, then assert. Production code never
// calls it (Shutdown drains the same group, bounded by its context).
func (s *Server) waitBackgroundReviews() { s.bgReviews.Wait() }

// waitGroomingApply blocks until every detached on-approval grooming apply
// (E54.77 / #3232) has finished — the deterministic sync point tests use to
// assert on the audit rows the detached apply writes. Production code never
// calls it (Shutdown drains the same group, bounded by its context).
func (s *Server) waitGroomingApply() { s.bgGroomingApply.Wait() }

// waitReportApply blocks until every detached proposal-report apply started
// through startDetachedReportApply (#4012) has finished — the deterministic
// sync point tests use to assert on the rows a detached apply writes.
// Production code never calls it (Shutdown drains the same group, bounded by
// its context).
func (s *Server) waitReportApply() { s.bgReportApply.Wait() }

// waitUpkeepApply blocks until every detached on-approval upkeep apply
// (#3924) has finished — the deterministic sync point tests use to assert on
// the audit rows and filings the detached loop produces. The upkeep loop runs
// on bgReportApply (#4012), so this is waitReportApply under its original
// name. Production code never calls it.
func (s *Server) waitUpkeepApply() { s.bgReportApply.Wait() }

// waitUpkeepInflight blocks until every detached in-flight advisory pass
// (#3763) has finished — the test sync point. Production code never calls it
// (Shutdown drains the same group, bounded by its context).
func (s *Server) waitUpkeepInflight() { s.bgUpkeepInflight.Wait() }

// waitBranchSweeps blocks until every detached cancel-path run-branch sweep
// (E68.67 / #3562) has finished — the deterministic sync point tests use to
// assert on the run_branches_swept row. Production code never calls it.
func (s *Server) waitBranchSweeps() { s.bgBranchSweeps.Wait() }

// waitHoldNotices blocks until every detached until_merged unsatisfiable page
// (#4762) has finished — the test sync point. Production code never calls it.
func (s *Server) waitHoldNotices() { s.bgHoldNotices.Wait() }

// waitCampaignBoardSweeps blocks until every detached campaign_started board
// sweep (#5266) has finished — the deterministic sync point tests use to
// assert on the board moves. Production code never calls it.
func (s *Server) waitCampaignBoardSweeps() { s.bgCampaignBoardSweeps.Wait() }

// waitRefinementFiling blocks until every detached refinement filing (#4153)
// has finished — the deterministic sync point tests use to assert on the
// ledger rows, audit entries and tracker state a detached filing writes.
// Production code never calls it (Shutdown drains the same group, bounded by
// its context).
func (s *Server) waitRefinementFiling() { s.bgRefinementFiling.Wait() }

// waitSplitFiling blocks until every detached split filing (#3925) has
// finished — the deterministic sync point tests use before asserting on the
// File requests and audit markers a detached filing writes. Production code
// never calls it (Shutdown drains the same group, bounded by its context).
func (s *Server) waitSplitFiling() { s.bgSplitFiling.Wait() }

// resolveRepoScope resolves the GitHub App installation for owner/name into a
// forge.CredentialScope (ADR-058 / #1855), the input the scope-taking
// githubclient surface and workmgmt.Target now take instead of a bare int64.
// GetRepoInstallation stays the unscoped resolution primitive — it PRODUCES a
// scope, so there is no scoped variant of it — and this helper wraps it plus
// forge.FromGitHubInstallationID so the workitems / defer-concern /
// refinement-file resolution blocks share one conversion.
//
// It preserves the exact caller-visible discrimination those inline blocks had:
// forge.ErrNotInstalled (the App is genuinely not installed on the repo)
// returns the ZERO scope with a nil error — the forge-optional posture, so the
// provider fails closed downstream with its own actionable typed error — while a
// transient/network failure returns a non-nil error the caller surfaces as a
// 502 rather than masking it as the misleading provider "no installation"
// message. The caller must have already checked s.cfg.GitHub != nil.
func (s *Server) resolveRepoScope(ctx context.Context, owner, name string) (forge.CredentialScope, error) {
	instID, err := s.cfg.GitHub.GetRepoInstallation(ctx, forge.RepoRef{Owner: owner, Name: name})
	switch {
	case err == nil:
		return forge.FromGitHubInstallationID(instID), nil
	case errors.Is(err, forge.ErrNotInstalled):
		return forge.CredentialScope{}, nil
	default:
		return forge.CredentialScope{}, err
	}
}

// buildHandler wires the route mux and the middleware chain.
//
// Middleware order, outermost first:
//
//	recovery → requestID → logging → bearerAuth → csrf → mux
//
// Recovery is outermost so panics in any later layer become 500s.
// Request ID is set before logging so log lines can carry it. Auth
// runs after logging so the request is logged even if auth rejects.
//
// bearerAuth resolves Authorization: Bearer fhk_… tokens via the
// configured APITokenRepo; absent / invalid bearer headers fall
// through to the anonymous Identity and individual handlers
// decide whether anonymous is acceptable.
//
// csrf enforces the double-submit token pattern (E4.6 #152) for
// state-changing methods on session-cookie-authed requests. It
// runs after bearerAuth so it can branch on the resolved Identity:
// bearer tokens and anonymous requests bypass the check.
//
// The /mcp route (ADR-076 / #2390) sits INSIDE this same chain — it is
// authenticated by the same bearerAuth pass as every REST route and is
// csrf-exempt because it is a non-cookie, non-browser JSON-RPC transport
// whose handler independently refuses any cookie-session identity.
func (s *Server) buildHandler() http.Handler {
	h := s.routeHandler()
	h = s.csrf(h)
	h = s.bearerAuth(s.cfg.APITokenRepo, s.cfg.MCPTokenRepo, s.cfg.AuthRepo)(h)
	h = s.webUI(h)
	h = logging(s.cfg.Logger)(h)
	h = requestID(h)
	h = recovery(s.cfg.Logger)(h)
	return h
}

// routeHandler applies the watch act budget after authentication, before
// entering either verb (including body decoding and target resolution).
func (s *Server) routeHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	return watchAllStopDeadline(mux)
}

// ObserveParkedReviewForDrive evaluates one parked review stage of a
// drive-enabled run against the poll-driven mechanical rules (#1023):
// reviews_settled_gate when every configured implement reviewer
// reached a terminal verdict, and checks_green_awaiting_merge when the
// review evidence is complete AND every required PR check is green —
// the derived awaiting_merge presentation status with a distilled
// merge next action. It satisfies mergereconciler.DriveObserver, which
// invokes it on the open-PR branch of each tick.
//
// awaiting_merge is presentation-only: this method emits audit entries
// and never transitions the stage — the merge itself stays a judgment
// point (drive.RuleMerge), resolved by the webhook/poll once the forge
// performs it. Since #3464 the GitLab fix-up/consolidated implement-review
// paths dispatch too (forgeCompareFor), so a GitLab run's review evidence
// completes and checks_green_awaiting_merge fires the same as a GitHub
// run's. Best-effort and idempotent: every read failure skips quietly
// (the next tick retries) and each rule is recorded at most once per
// stage via Engine.Recorded.
func (s *Server) ObserveParkedReviewForDrive(ctx context.Context, stage *run.Stage, prURL string) {
	if s.drive == nil || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil || stage == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil || !runRow.Drive {
		return
	}

	roundState := s.implementReviewRound(ctx, runRow)
	if !roundState.ok {
		return
	}
	configured, terminal, started := roundState.configured, roundState.terminal, roundState.started

	settled := started && planreview.Settled(configured, terminal)
	if settled && !s.drive.Recorded(ctx, stage.RunID, &stage.ID, drive.RuleReviewsSettledGate) {
		s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
			Rule:  drive.RuleReviewsSettledGate,
			From:  "implement_reviews:in_flight",
			To:    "review_gate:decision_ready",
			Event: fmt.Sprintf("%d of %d implement reviews terminal", terminal, configured),
			NextAction: &drive.NextAction{
				Action: "review_pr",
				Detail: "all configured implement reviews are terminal; read the verdicts and review the PR",
				PRURL:  prURL,
			},
		})
	}

	// A round configured but never dispatched is non-terminal evidence
	// (#1060): reviewers exist on the spec yet no implement_review_started
	// landed — the decomposed-parent consolidated-review case, where the
	// gating review runs against the parent's consolidated diff. Park
	// rather than advance to awaiting_merge; only a genuinely
	// reviewer-less run (configured==0) is vacuously terminal and may
	// advance on a never-dispatched round.
	if !started && configured > 0 {
		return
	}

	// Review evidence is complete when nothing was configured to wait
	// for (configured==0 and no round dispatched — vacuously terminal,
	// mirrors checkPlanReviewSettled's configured-but-not-dispatched
	// posture) or the dispatched round settled.
	if started && !settled {
		return
	}
	green, checksResolved := s.reviewChecksResolution(ctx, runRow, stage)
	if checksResolved && !green {
		// Negative mirror (#1045) + recovery (#3414): review evidence is
		// complete but the required checks are not all green. Guarded on
		// checksResolved: an UNRESOLVED run (nil snapshot, #2497)
		// deliberately falls THROUGH to the acceptance gate and the
		// awaiting_merge stamp rather than parking — the local MCP loop
		// never captures a snapshot, so parking would suppress
		// checks_green_awaiting_merge on every local run and wedge merge_run
		// (delegation.evalGatesResolvedCIGreen keys may_merge on that rule).
		// reviewChecksFailed / reviewChecksPending both return nil for a nil
		// snapshot, so this branch is inert when unresolved anyway.
		if failed := s.reviewChecksFailed(ctx, runRow, stage); len(failed) > 0 {
			// A required check carries a RED VERDICT (not merely a
			// superseded cancelled/stale conclusion, #3414) → park in the
			// derived ci_failed state with a classify next action naming the
			// failed check(s). Idempotent on LatestRuleIs, NOT Recorded: a
			// persistent red across ticks still stamps once, but a NEW red
			// after a ci_recovered (or awaiting_merge) supersession re-parks
			// — the park is re-evaluated against the live rows every tick
			// rather than latched at the first observation.
			if s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleCIFailed) {
				return
			}
			names := strings.Join(failed, ", ")
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleCIFailed,
				From:  "review:awaiting_approval",
				To:    "ci_failed",
				Event: "required PR checks red: " + names,
				NextAction: &drive.NextAction{
					Action: "classify_ci_failure",
					Detail: "required PR checks concluded red (" + names + "); classify the failure and route per the next_actions arms",
					PRURL:  prURL,
				},
			})
			return
		}
		// No red verdict (#4706). A cancelled/stale conclusion AT the run's
		// current recorded head was not superseded by a newer push, so
		// nothing will re-run it: park ci_cancelled with a retrigger next
		// action instead of ignoring it. The head is resolved lazily (only
		// past the ci_failed park, so a red verdict always outranks a
		// cancellation) from the audit-ledger head
		// (auditcomplete.LatestReportedHeadSHA) — not a forge read. A
		// cancellation at an OLDER recorded head stays ignored (#3414).
		head, headOK, herr := s.latestRunHeadSHA(ctx, stage.RunID)
		if herr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"drive: current recorded head unresolvable; ci_cancelled undetermined this tick",
				slog.String("run_id", stage.RunID.String()), slog.String("error", herr.Error()))
		}
		headKnown := herr == nil && headOK
		if headKnown {
			if cancelled := s.reviewChecksCancelledAtHead(ctx, runRow, stage, head); len(cancelled) > 0 {
				// Idempotent on LatestRuleIs, like ci_failed: a persistent
				// cancellation stamps once, but a new one after a
				// ci_recovered / awaiting_merge supersession re-parks.
				if s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleCICancelled) {
					return
				}
				names := ciCancelledCheckNamesProse(cancelled)
				headLabel := truncate(neutralizeUntrustedFixupText(head), 40)
				s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
					Rule:  drive.RuleCICancelled,
					From:  "review:awaiting_approval",
					To:    "ci_cancelled",
					Event: "required PR checks cancelled at the current recorded head " + headLabel + ": " + names,
					NextAction: &drive.NextAction{
						Action: drive.NextActionRetriggerCI,
						Detail: "required PR checks (" + names + ") concluded cancelled/stale at the current recorded head " + headLabel + " and no newer push will re-run them; re-run them with fishhawk_retrigger_ci",
						PRURL:  prURL,
					},
				})
				return
			}
		} else if s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleCICancelled) {
			// The head is unresolvable (read error or no recorded head), so
			// whether the cancellation is still current cannot be decided:
			// hold the ci_cancelled park rather than lift it on no evidence.
			return
		}
		// No required check carries a red verdict, yet the checks are not
		// green — they are pending or were superseded by a newer head
		// (cancelled/stale). If the run's LATEST auto-advance is ci_failed,
		// the park tripped on a superseded conclusion (the #3414 wedge):
		// stamp ci_recovered, which supersedes the derived ci_failed status
		// so next_actions leaves the ci_failed_unroutable dead end. A
		// ci_cancelled latest whose cancellation is no longer at the current
		// recorded head (a newer head landed, #4706) is lifted the same way.
		// When the latest is neither there is nothing to recover — return
		// silently as before (a merely-pending check never advances).
		recoverFrom := drive.Rule("")
		switch {
		case s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleCIFailed):
			recoverFrom = drive.RuleCIFailed
		case s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleCICancelled):
			recoverFrom = drive.RuleCICancelled
		}
		if recoverFrom != "" {
			pending := s.reviewChecksPending(ctx, runRow, stage)
			var event, detail string
			if recoverFrom == drive.RuleCIFailed {
				names := strings.Join(pending, ", ")
				event = "no required PR check carries a red verdict at the latest observed head; awaiting: " + names
				detail = "the red conclusion that parked this run was superseded by a newer head; wait for the remaining required checks (" + names + ") to conclude"
			} else {
				names := ciCancelledCheckNamesProse(pending)
				event = "no required PR check is cancelled at the current recorded head; awaiting: " + names
				detail = "the cancellation that parked this run is no longer at the current recorded head; wait for the remaining required checks (" + names + ") to conclude"
			}
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleCIRecovered,
				From:  string(recoverFrom),
				To:    "review:awaiting_approval",
				Event: event,
				NextAction: &drive.NextAction{
					Action: "await_checks",
					Detail: detail,
					PRURL:  prURL,
				},
			})
		}
		return
	}
	// Acceptance-gate consultation (E31.17 / #1568). On a run whose workflow
	// declares an acceptance stage the merge is gated on the acceptance_passed
	// evidence condition (ADR-049 decision #6) — awaiting_merge must NOT fire
	// while acceptance is pending, settled-outcome-unknown, or failed. The
	// single acceptanceGateState classifier (shared with AutoDriveRunGate)
	// decides. FAIL-CLOSED (binding approval condition 1): a ListStagesForRun
	// or acceptance-outcome audit read error must NOT fall through to
	// checks_green_awaiting_merge / merge_pr — the observer skips advancing
	// (leaving the prior drive state) and logs, so the next tick retries.
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"drive: list stages for acceptance gate failed; skipping advance (fail-closed)",
			slog.String("run_id", stage.RunID.String()), slog.String("error", err.Error()))
		return
	}
	gateState, gerr := s.acceptanceGateState(ctx, runRow, stages)
	if gerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"drive: acceptance gate read failed; skipping advance (fail-closed)",
			slog.String("run_id", stage.RunID.String()), slog.String("error", gerr.Error()))
		return
	}
	switch gateState {
	case acceptanceGatePending:
		// Idempotent on LatestRuleIs (run-wide latest), NOT Recorded
		// (per-(run,stage) ever-recorded): a fix-up re-park stamps a LATER
		// fixup_rereview_repark entry that supersedes this one, so when the
		// re-review re-settles the current derived status must be
		// re-asserted (else GET /v0/runs derived_status stays stale and the
		// drive loop parks — #2122 / #1961).
		if !s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleAcceptancePending) {
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleAcceptancePending,
				From:  "review:awaiting_approval",
				To:    "acceptance_pending",
				Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved) + "; acceptance stage has not settled a verdict",
				NextAction: &drive.NextAction{
					Action: "await_acceptance",
					Detail: checksAcceptanceLead(checksResolved) + "; the acceptance stage has not settled — dispatch/await the acceptance stage before merging (ADR-049 decision #6)",
					PRURL:  prURL,
				},
			})
		}
		return
	case acceptanceGateOutcomeUnknown:
		// Idempotent on LatestRuleIs, not Recorded: a fix-up re-park
		// supersedes this stamp, so the current derived status is
		// re-asserted when the re-review re-settles (#2122 / #1961).
		if !s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleAcceptanceOutcomeUnknown) {
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleAcceptanceOutcomeUnknown,
				From:  "review:awaiting_approval",
				To:    "acceptance_settled_outcome_unknown",
				Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved) + "; acceptance stage settled with no recorded verdict",
				NextAction: &drive.NextAction{
					Action: "read_acceptance_audit",
					Detail: checksAcceptanceLead(checksResolved) + "; the acceptance stage settled but no acceptance_outcome_recorded verdict is visible — read the audit trail (fail toward read, not toward merge)",
					PRURL:  prURL,
				},
			})
		}
		return
	case acceptanceGateVerdictUnshipped:
		// E72.11 / #3447: the acceptance stage settled succeeded (trace upload
		// landed) but its verdict never reached the backend — the detached
		// reaper recorded a LIVE stage-scoped acceptance_verdict_unshipped
		// marker. Park on read + retry, NEVER the merge ritual: the default arm
		// below would stamp checks_green_awaiting_merge on a run with no
		// recorded verdict. Idempotent on LatestRuleIs, not Recorded, for the
		// same #2122 / #1961 reason as the sibling arms.
		if !s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleAcceptanceVerdictUnshipped) {
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleAcceptanceVerdictUnshipped,
				From:  "review:awaiting_approval",
				To:    string(drive.RuleAcceptanceVerdictUnshipped),
				Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved) + "; acceptance stage succeeded but its verdict was never shipped",
				NextAction: &drive.NextAction{
					Action: "read_acceptance_audit",
					Detail: checksAcceptanceLead(checksResolved) + "; the acceptance stage succeeded but the runner's verdict upload failed — read the " + CategoryAcceptanceVerdictUnshipped + " audit entry, then fishhawk_retry_stage the acceptance stage to re-run it (a re-dispatch retires the marker); never merge on it",
					PRURL:  prURL,
				},
			})
		}
		return
	case acceptanceGateTriage:
		// Idempotent on LatestRuleIs, not Recorded: a fix-up re-park
		// supersedes this stamp, so the current derived status is
		// re-asserted when the re-review re-settles (#2122 / #1961).
		if !s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleAcceptanceTriage) {
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleAcceptanceTriage,
				From:  "review:awaiting_approval",
				To:    "acceptance_triage",
				Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved) + "; newest acceptance verdict failed",
				NextAction: &drive.NextAction{
					Action: "read_acceptance_triage",
					Detail: checksAcceptanceLead(checksResolved) + "; the acceptance verdict failed — read the acceptance_triage_decided disposition and arbitrate before merging",
					PRURL:  prURL,
				},
			})
		}
		return
	default:
		// acceptanceGatePassed / acceptanceGateNotDeclared /
		// acceptanceGateSkippedOutOfScope / acceptanceGateNotValidated /
		// acceptanceGateArbitrated / acceptanceGateUndecidable: the merge
		// is not (or no longer) acceptance-gated — fall through to the
		// RuleChecksGreenAwaitingMerge stamp below (derived status awaiting_merge,
		// merge_pr next_action). This default arm's membership is the same set the
		// shared acceptanceGateAdmitsMerge predicate admits; acceptanceGateArbitrated
		// (E66.37 / #2474) is a deliberate merge-eligible arm — a FAILED verdict
		// whose PAGED triage an operator discharged with an audited, sequence-bound
		// acceptance_triage_arbitrated entry, so the run leaves the acceptance_triage
		// park for awaiting_merge. An out-of-scope skip (E38.3 / #1877) is a
		// legitimate terminal disposition equivalent to a recorded pass, so it
		// intentionally lands here rather than parking in
		// acceptance_settled_outcome_unknown; a not_validated short-circuit verdict
		// (#2347) lands here for the same reason — it verified zero criteria, but
		// it is a RECORDED outcome and merge-eligible, so parking it would wedge
		// every no-live-target run. An undecidable verdict (#2512) lands here
		// third: the stage RAN and could not decide a criterion with nothing
		// failing, which is a recorded, merge-eligible outcome carrying NO
		// triageable defect — parking it in acceptance_settled_outcome_unknown (or
		// in acceptance_triage, which routes an arbitration the state has no
		// disposition for) would wedge exactly the runs this change exists to
		// unwedge. All three are enumerated deliberately: this
		// fall-through is the documented arm, not an incidental default. The
		// distinguishing operator signal is the MCP next_actions state, not this
		// derived status. The latest-entry supersession in applyDriveSurfaces
		// upgrades a prior acceptance_pending stamp to awaiting_merge once
		// acceptance passes, is skipped, or settles not-validated.
	}
	// Idempotent on Recorded (per-(run,stage) ever-recorded) EXCEPT when the
	// run's latest entry is a CI park (ci_failed, ci_recovered or
	// ci_cancelled, #4706) or the
	// review-coverage hold (#4219, see below): a run that
	// reached awaiting_merge, then parked ci_failed on a superseded head, must
	// RE-ASSERT awaiting_merge once the checks go green — delegation's
	// evalGatesResolvedCIGreen and applyDriveSurfaces' derived_status both key
	// on the LATEST entry, so a stale checks_green stamp buried under the
	// ci_failed park would leave the run wedged (#3414). Every OTHER
	// supersession — in particular fixup_rereview_repark — keeps the #2122
	// Recorded scoping, so these carve-outs are deliberately narrow. The
	// acceptance arms above already dedup on LatestRuleIs, so an
	// acceptance-declaring run re-stamps on its own after a recovery and needs
	// no carve-out here.
	//
	// Review-coverage hold (#4219), consulted BEFORE that guard so an
	// already-stamped awaiting_merge parent with an uncovered slice is
	// re-stamped as held on its next tick. A decomposed parent whose review
	// evidence settled with no successful verdict covering some slice parks
	// in review_coverage_incomplete instead of awaiting_merge — the same
	// predicate the merge endpoint refuses on. Idempotent on LatestRuleIs.
	// FAIL-CLOSED: a read error skips the advance (the next tick retries),
	// never falls through to merge_pr. The hold is the second carve-out on the
	// Recorded guard: once a re-run verdict clears it, awaiting_merge is
	// re-asserted, because derived_status and delegation key on the LATEST
	// entry.
	coverage, cerr := s.reviewCoverageRefusal(ctx, runRow)
	if cerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"drive: review-coverage read failed; skipping advance (fail-closed)",
			slog.String("run_id", stage.RunID.String()), slog.String("error", cerr.Error()))
		return
	}
	if coverage != nil {
		if !s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleReviewCoverageIncomplete) {
			s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
				Rule:  drive.RuleReviewCoverageIncomplete,
				From:  "review:awaiting_approval",
				To:    string(drive.RuleReviewCoverageIncomplete),
				Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved) + "; a decomposed slice is not covered by a successful agent review",
				NextAction: &drive.NextAction{
					Action: reviewCoverageDriveAction(coverage),
					Detail: coverage.Message,
					PRURL:  prURL,
				},
			})
		}
		return
	}
	if s.drive.Recorded(ctx, stage.RunID, &stage.ID, drive.RuleChecksGreenAwaitingMerge) &&
		!s.ciParkIsLatest(ctx, stage.RunID) &&
		!s.drive.LatestRuleIs(ctx, stage.RunID, drive.RuleReviewCoverageIncomplete) {
		return
	}
	adv := s.advisoryOutstandingFor(ctx, stage.RunID, roundState.rejects, roundState.verdictsUnreadable)
	s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
		Rule:  drive.RuleChecksGreenAwaitingMerge,
		From:  "review:awaiting_approval",
		To:    "awaiting_merge",
		Event: "review evidence terminal and " + checksEvidencePhrase(checksResolved),
		NextAction: &drive.NextAction{
			Action: "merge_pr",
			Detail: checksMergeDetail(checksResolved, adv),
			PRURL:  prURL,
		},
	})
}

// implementRoundState is the LATEST implement-review round's derived
// state, returned by implementReviewRound. configured/terminal/started/ok
// carry the original (#1060) gate signals; rejects and verdictsUnreadable
// (#2487) add the round-scoped advisory-reject derivation used to qualify
// the awaiting_merge next_action.Detail.
type implementRoundState struct {
	// configured is the round's configured implement-reviewer count;
	// terminal is how many terminal entries (implement_reviewed /
	// _failed / _skipped) landed after the latest started entry.
	configured, terminal int
	// rejects is the number of implement_reviewed entries in THIS round
	// whose decoded Verdict == VerdictReject. Round-scoped by
	// construction (only entries above the latest started sequence are
	// counted), so a reject a later fix-up round superseded does not
	// count.
	rejects int
	// started is true when an implement_review_started entry exists; ok
	// is false on any audit read failure (the poll-driven caller skips
	// and retries next tick).
	started, ok bool
	// verdictsUnreadable is set when an implement_reviewed payload in
	// this round failed to decode (#2487, binding condition 1). A broken
	// verdict read must NOT contribute zero rejects and fall through to
	// the clean all-clear — it forces the same read-first hedge the
	// nil/erroring ConcernRepo takes, so Known cannot stay true on the
	// strength of the concern read alone while the verdict read is broken.
	verdictsUnreadable bool
	// startedSequence is the audit sequence of the round's started entry; 0
	// when no round was dispatched.
	startedSequence int64
}

// outstanding reports whether configured agent reviewers still owe the round a
// terminal entry. A configured round that never started is outstanding (#1060).
func (r implementRoundState) outstanding() bool {
	return r.configured > 0 && (!r.started || r.terminal < r.configured)
}

// implementReviewRound reports the run's LATEST implement-review
// round: whether one was dispatched (an implement_review_started entry
// exists), how many agents it was configured with, how many terminal
// entries (implement_reviewed / _failed / _skipped) landed after it, and
// how many of the round's implement_reviewed verdicts were rejects
// (#2487). Rounds are delimited by started entries — a fix-up re-park
// dispatches a fresh round whose started entry supersedes the prior
// one, so a settled FIRST round can never satisfy the gate while the
// re-review is still in flight, and a reject the prior round recorded is
// never counted against the fresh one. ok=false on any audit read
// failure (the poll-driven caller skips and retries next tick).
func (s *Server) implementReviewRound(ctx context.Context, runRow *run.Run) implementRoundState {
	startedEntries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, "implement_review_started")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "drive: list implement_review_started failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()))
		return implementRoundState{}
	}
	if len(startedEntries) == 0 {
		// No round dispatched yet. Resolve the configured agent count
		// from the spec so the caller can distinguish a genuinely
		// reviewer-less run (configured==0, vacuously terminal) from a
		// run with reviewers configured but no round dispatched
		// (configured>0, non-terminal — #1060's decomposed-parent
		// consolidated-review case).
		var configuredFromSpec int
		if cfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypeImplement); cfg != nil {
			configuredFromSpec = cfg.AgentCount()
		}
		return implementRoundState{configured: configuredFromSpec, ok: true}
	}
	latest := startedEntries[0]
	for _, e := range startedEntries {
		if e.Sequence > latest.Sequence {
			latest = e
		}
	}

	st := implementRoundState{started: true, ok: true, startedSequence: latest.Sequence}
	var startedPayload planreview.ReviewStartedPayload
	if uerr := json.Unmarshal(latest.Payload, &startedPayload); uerr == nil {
		st.configured = startedPayload.ConfiguredAgents
	}
	if st.configured == 0 {
		// Pre-#600-payload or malformed entry: fall back to the spec.
		if cfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypeImplement); cfg != nil {
			st.configured = cfg.AgentCount()
		}
	}

	for _, cat := range []string{"implement_reviewed", "implement_review_failed", "implement_review_skipped"} {
		entries, lerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, cat)
		if lerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "drive: list terminal implement-review entries failed",
				slog.String("run_id", runRow.ID.String()),
				slog.String("category", cat),
				slog.String("error", lerr.Error()))
			return implementRoundState{}
		}
		for _, e := range entries {
			if e.Sequence <= latest.Sequence {
				continue
			}
			st.terminal++
			if cat != "implement_reviewed" {
				continue
			}
			// Decode the verdict to count round-scoped advisory rejects
			// (#2487). A payload that fails to decode does NOT silently
			// contribute zero rejects (binding condition 1): it flags the
			// round's verdict read as unreadable so the caller hedges toward
			// read rather than emitting a clean all-clear on a broken read
			// (a truncated review response returning as success is a known
			// live failure mode). The terminal count is unaffected — the
			// entry still exists as a terminal verdict.
			var reviewed planreview.ImplementReviewedPayload
			if uerr := json.Unmarshal(e.Payload, &reviewed); uerr != nil {
				st.verdictsUnreadable = true
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "drive: decode implement_reviewed verdict failed; hedging awaiting_merge detail toward read",
					slog.String("run_id", runRow.ID.String()),
					slog.String("error", uerr.Error()))
				continue
			}
			if reviewed.Verdict == planreview.VerdictReject {
				st.rejects++
			}
		}
	}
	return st
}

// advisoryOutstanding is the run's outstanding advisory-verdict state at
// awaiting_merge stamp time (#2487): the round-scoped reject count and
// the run-wide open-concern count, plus Known — false when the state
// could not be read (a nil/erroring ConcernRepo OR an unreadable verdict
// payload) and the detail must degrade to an explicit read-first hedge
// rather than a clean all-clear.
type advisoryOutstanding struct {
	// Rejects is round-scoped (the latest implement-review round);
	// Concerns is run-wide across both stage kinds. The two windows
	// differ deliberately (#2487, binding condition 4); the detail
	// wording names each scope so the side-by-side counts do not imply a
	// shared window.
	Rejects, Concerns int
	Known             bool
}

// advisoryOutstandingFor derives the outstanding advisory-verdict state
// for the awaiting_merge stamp (#2487). It does NOT change control flow —
// an unknown advisory state still stamps RuleChecksGreenAwaitingMerge
// with Action merge_pr (the local MCP loop and delegation's may_merge
// both key on that rule firing); only the Detail prose degrades to the
// read-first hedge. Known=false when the verdict read was broken
// (verdictsUnreadable, binding condition 1), when ConcernRepo is nil, or
// when ListOpenByRun errors — the run's established "fail toward read,
// not toward merge" posture.
func (s *Server) advisoryOutstandingFor(ctx context.Context, runID uuid.UUID, rejects int, verdictsUnreadable bool) advisoryOutstanding {
	if verdictsUnreadable {
		// A broken verdict read must not leave Known true on the strength
		// of the concern read alone (binding condition 1).
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "drive: advisory rejects unreadable; hedging awaiting_merge detail toward read",
			slog.String("run_id", runID.String()))
		return advisoryOutstanding{Known: false}
	}
	if s.cfg.ConcernRepo == nil {
		return advisoryOutstanding{Known: false}
	}
	open, err := s.cfg.ConcernRepo.ListOpenByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "drive: list open concerns for awaiting_merge detail failed; hedging toward read",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return advisoryOutstanding{Known: false}
	}
	return advisoryOutstanding{Rejects: rejects, Concerns: len(open), Known: true}
}

// reviewChecksResolution is the tri-state resolution of the run's
// required checks against the review stage (#2497). It distinguishes
// "we never looked up branch protection" (resolved=false) from "zero
// required checks are declared" (resolved=true, green=true) — the
// vacuous-truth hole the old bool reviewChecksGreen collapsed by
// returning true for BOTH a nil AND an empty snapshot.
//
//   - resolved=false: ONLY when the snapshot is absent
//     (RequiredChecksSnapshot == nil) — protection was never looked
//     up, so greenness is unknown. Every local MCP run has a nil
//     snapshot, so this is the common local path.
//   - (true, true): a present snapshot with zero Contexts (a repo
//     that genuinely declares zero required checks — legitimately
//     green), or a present snapshot whose every declared context has
//     a StatePass row.
//   - (false, true): a present snapshot with at least one declared
//     context that is not StatePass, or an unwired StageCheckRepo —
//     resolved but not (yet) green. Conservative on any gap: a
//     missing row or a non-pass state reports not green, so the
//     derived awaiting_merge can never overstate readiness.
//
// An ABSENT snapshot is never reported green — that is the #2497 fix.
func (s *Server) reviewChecksResolution(ctx context.Context, runRow *run.Run, stage *run.Stage) (green bool, resolved bool) {
	if runRow.RequiredChecksSnapshot == nil {
		return false, false
	}
	if len(runRow.RequiredChecksSnapshot.Contexts) == 0 {
		return true, true
	}
	if s.cfg.StageCheckRepo == nil {
		return false, true
	}
	for _, name := range runRow.RequiredChecksSnapshot.Contexts {
		check, err := s.cfg.StageCheckRepo.LatestForStageAndName(ctx, stage.ID, name)
		if err != nil || check.State != stagecheck.StatePass {
			return false, true
		}
	}
	return true, true
}

// checksEvidencePhrase is the audit Event clause describing the
// required-checks evidence for a drive stamp (#2497). When the checks
// were resolved it asserts greenness as before; when they were not
// resolved (nil snapshot) it states so honestly rather than claiming
// green on a run where nothing was looked up.
func checksEvidencePhrase(resolved bool) string {
	if resolved {
		return "required PR checks green"
	}
	return "required checks were not resolved for this run (no protection snapshot)"
}

// checksMergeDetail is the next_action.Detail for a merge-eligible
// drive stamp (#2497, #2487). It composes a checks lead with an advisory
// qualifier so the last sentence an operator reads before merging can
// never read as an all-clear while a reviewer has rejected or a concern
// is unresolved. Three branches:
//
//   - Known with zero rejects AND zero concerns: TODAY'S TWO STRINGS
//     byte-for-byte (a clean run gets no noisier — #2487 keeps the clean
//     sentence).
//   - Known with a non-zero count: the lead becomes "all blocking gates
//     resolved" (the phrase "all gates resolved" MUST NOT appear), the
//     counts are stated with their distinct scopes, and the line names
//     the dispositions rather than only the merge.
//   - Known==false: the advisory state could not be read (a nil/erroring
//     ConcernRepo or an unreadable verdict payload) — degrade to an
//     explicit read-first hedge naming the gate view, matching the run's
//     "fail toward read, not toward merge" posture.
func checksMergeDetail(resolved bool, adv advisoryOutstanding) string {
	if adv.Known && adv.Rejects == 0 && adv.Concerns == 0 {
		if resolved {
			return "all gates resolved and required checks are green; review and merge the PR"
		}
		return "all gates resolved; required checks were not resolved for this run (no protection snapshot) — verify CI on the PR before merging"
	}
	lead := "all blocking gates resolved" + checksMergeChecksClause(resolved)
	if !adv.Known {
		return lead + "; the outstanding advisory verdicts could not be read — read the gate view (fishhawk_get_gate_view) before merging"
	}
	return lead + "; " + advisoryCountsPhrase(adv.Rejects, adv.Concerns) +
		" outstanding — read them with fishhawk_get_gate_view, then merge, route a fix-up with fishhawk_fixup_stage, or waive with fishhawk_waive_concern"
}

// checksMergeChecksClause is the required-checks clause shared by the
// qualified checksMergeDetail branches (#2487). It mirrors the clean
// strings' checks wording so the qualified detail reads consistently.
func checksMergeChecksClause(resolved bool) string {
	if resolved {
		return " and required checks are green"
	}
	return "; required checks were not resolved for this run (no protection snapshot)"
}

// advisoryCountsPhrase renders the non-zero advisory counts for the
// qualified checksMergeDetail (#2487). Each count names its own scope —
// the reject count is round-scoped (the latest implement-review round)
// and the concern count is run-wide across both stage kinds (binding
// condition 4) — so the side-by-side counts never imply a shared window.
// A zero half is omitted entirely; at least one half is non-zero by the
// caller's contract.
func advisoryCountsPhrase(rejects, concerns int) string {
	var parts []string
	if rejects > 0 {
		parts = append(parts, fmt.Sprintf("%d advisory %s (latest review round)", rejects, pluralize(rejects, "reject", "rejects")))
	}
	if concerns > 0 {
		parts = append(parts, fmt.Sprintf("%d unresolved %s (run-wide)", concerns, pluralize(concerns, "concern", "concerns")))
	}
	return strings.Join(parts, " and ")
}

// pluralize returns singular when n == 1 and plural otherwise.
func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// checksAcceptanceLead is the leading required-checks clause on an
// acceptance-park next_action.Detail (#2497). Threaded through ALL
// THREE acceptance parks — pending, outcome_unknown, triage (binding
// approval condition 1) — because every local run has a nil snapshot,
// so an operator parked at any of them must be told the checks were
// never resolved rather than that they are green.
func checksAcceptanceLead(resolved bool) string {
	if resolved {
		return "required checks are green"
	}
	return "required checks were not resolved for this run (no protection snapshot) and must be verified on the PR before merging"
}

// ciParkIsLatest reports whether the run's latest run_auto_advanced entry
// is a CI park — ci_failed, ci_recovered (#3414) or ci_cancelled (#4706).
// It is the narrow carve-out on the checks_green_awaiting_merge Recorded
// guard: a run that went green after a CI park must re-assert
// awaiting_merge because delegation.evalGatesResolvedCIGreen and
// derived_status both key on the LATEST entry. Fail-open exactly like
// LatestRuleIs (a degraded audit read re-stamps rather than suppressing
// awaiting_merge forever).
func (s *Server) ciParkIsLatest(ctx context.Context, runID uuid.UUID) bool {
	return s.drive.LatestRuleIs(ctx, runID, drive.RuleCIFailed) ||
		s.drive.LatestRuleIs(ctx, runID, drive.RuleCIRecovered) || s.drive.LatestRuleIs(ctx, runID, drive.RuleCICancelled)
}

// ciCancelledProseMaxNames and ciCancelledProseMaxNameBytes bound the
// check-name list the ci_cancelled Event/Detail render (#4706).
const (
	ciCancelledProseMaxNames     = 5
	ciCancelledProseMaxNameBytes = 100
)

// ciCancelledCheckNamesProse renders required-check context names for the
// NEW ci_cancelled park and recovery prose (#4706). The names come from the
// run's RequiredChecksSnapshot (branch protection / rulesets at run
// creation), and the text flows unbounded through the run_auto_advanced
// payload into GET /v0/runs next_action.detail and the MCP Reason, so each
// name is structure-neutralized then bounded with the package's
// truncate(neutralizeUntrustedFixupText(x), n) idiom (fixupRecoveryReasonLabel),
// at most ciCancelledProseMaxNames are listed, and the rest are counted as
// "(+N more)". The pre-existing ci_failed text is deliberately left as-is.
func ciCancelledCheckNamesProse(names []string) string {
	shown := names
	if len(shown) > ciCancelledProseMaxNames {
		shown = shown[:ciCancelledProseMaxNames]
	}
	parts := make([]string, 0, len(shown))
	for _, name := range shown {
		parts = append(parts, truncate(neutralizeUntrustedFixupText(name), ciCancelledProseMaxNameBytes))
	}
	out := strings.Join(parts, ", ")
	if omitted := len(names) - len(shown); omitted > 0 {
		out += fmt.Sprintf(" (+%d more)", omitted)
	}
	return out
}

// reviewChecksCancelledAtHead returns the required-check contexts whose
// latest row against the review stage concluded cancelled/stale AT head,
// the run's current recorded head (#4706, stagecheck CancelledAtHead). It
// iterates ONLY RequiredChecksSnapshot.Contexts — the same source
// reviewChecksFailed uses, never check_run payload text — and is
// conservative on the same gaps: a nil OR empty snapshot or an unwired
// StageCheckRepo returns nil, and an unreadable row is skipped, so
// ci_cancelled can never be over-claimed. A red verdict is not this
// helper's business (CancelledAtHead is false for it); the observer parks
// ci_failed first. The caller resolves head and never passes an unknown one.
func (s *Server) reviewChecksCancelledAtHead(ctx context.Context, runRow *run.Run, stage *run.Stage, head string) []string {
	if runRow.RequiredChecksSnapshot == nil || len(runRow.RequiredChecksSnapshot.Contexts) == 0 {
		return nil
	}
	if s.cfg.StageCheckRepo == nil {
		return nil
	}
	var cancelled []string
	for _, name := range runRow.RequiredChecksSnapshot.Contexts {
		check, err := s.cfg.StageCheckRepo.LatestForStageAndName(ctx, stage.ID, name)
		if err != nil {
			continue
		}
		if check.CancelledAtHead(head) {
			cancelled = append(cancelled, name)
		}
	}
	return cancelled
}

// reviewChecksFailed returns the required-check contexts whose latest
// row recorded against the review stage carries a RED VERDICT — the red
// mirror of reviewChecksResolution (#1045). Only a RedVerdict counts as
// red: a superseded cancelled/stale conclusion carries no verdict about
// the code and never trips ci_failed (#3414), and a StatePending
// (in-flight) or StateNotTracked (no row) check is not failed either — so
// neither a still-running check nor a head superseded by a newer push can
// over-claim a failure. A cancelled/stale conclusion AT the current
// recorded head is reviewChecksCancelledAtHead's (ci_cancelled, #4706),
// consulted only after this returns nothing, so a red verdict outranks it.
// Conservative on any gap: a nil OR empty snapshot
// or an unwired StageCheckRepo returns nil, so ci_failed can never be
// over-claimed (in particular an unresolved run never mirrors a failure —
// #2497).
func (s *Server) reviewChecksFailed(ctx context.Context, runRow *run.Run, stage *run.Stage) []string {
	if runRow.RequiredChecksSnapshot == nil || len(runRow.RequiredChecksSnapshot.Contexts) == 0 {
		return nil
	}
	if s.cfg.StageCheckRepo == nil {
		return nil
	}
	var failed []string
	for _, name := range runRow.RequiredChecksSnapshot.Contexts {
		check, err := s.cfg.StageCheckRepo.LatestForStageAndName(ctx, stage.ID, name)
		if err != nil {
			continue
		}
		if check.RedVerdict() {
			failed = append(failed, name)
		}
	}
	return failed
}

// reviewChecksPending returns the required-check contexts whose latest
// row against the review stage is neither a pass nor a red verdict —
// pending (in-flight), superseded (cancelled/stale), or untracked (no
// row). Used ONLY to name the outstanding contexts in the ci_recovered
// Event/Detail prose (#3414; the ci_cancelled recovery renders them through
// ciCancelledCheckNamesProse, #4706); it makes no gate decision. Conservative on
// any gap exactly like reviewChecksFailed: a nil OR empty snapshot or an
// unwired StageCheckRepo returns nil.
func (s *Server) reviewChecksPending(ctx context.Context, runRow *run.Run, stage *run.Stage) []string {
	if runRow.RequiredChecksSnapshot == nil || len(runRow.RequiredChecksSnapshot.Contexts) == 0 {
		return nil
	}
	if s.cfg.StageCheckRepo == nil {
		return nil
	}
	var pending []string
	for _, name := range runRow.RequiredChecksSnapshot.Contexts {
		check, err := s.cfg.StageCheckRepo.LatestForStageAndName(ctx, stage.ID, name)
		if err != nil {
			// No row (ErrNotFound) or a read error → the context is not
			// green and not a red verdict; name it as still-outstanding.
			pending = append(pending, name)
			continue
		}
		if check.State != stagecheck.StatePass && !check.RedVerdict() {
			pending = append(pending, name)
		}
	}
	return pending
}

// seedIdentityProviderMaps returns the forge-keyed provider and
// device-client-id maps for cfg, seeding the github entry from the single
// IdentityProvider / OAuthClientID fields when they are set (E66.4 / #2392).
//
// It is called from New STRICTLY BEFORE the nil-IdentityProvider → NoOp
// default and reads cfg.IdentityProvider directly, so a NoOp installed by
// that default is not visible here and cannot be seeded. That ordering is
// the first of binding constraint 8's two layers; the second is
// configuredIdentityProviders' type exclusion.
//
// Explicit map entries WIN over the seed, so a deployment that wires the
// maps directly is never overwritten. Fresh maps are returned rather than
// mutating the caller's, so New never writes through a map the caller still
// holds.
func seedIdentityProviderMaps(cfg Config) (map[string]identity.IdentityProvider, map[string]string) {
	providers := make(map[string]identity.IdentityProvider, len(cfg.IdentityProviders)+1)
	for name, p := range cfg.IdentityProviders {
		providers[name] = p
	}
	clientIDs := make(map[string]string, len(cfg.IdentityDeviceClientIDs)+1)
	for name, id := range cfg.IdentityDeviceClientIDs {
		clientIDs[name] = id
	}
	if cfg.IdentityProvider != nil {
		if _, ok := providers[identity.ProviderGitHub]; !ok {
			providers[identity.ProviderGitHub] = cfg.IdentityProvider
		}
		if _, ok := clientIDs[identity.ProviderGitHub]; !ok && cfg.OAuthClientID != "" {
			clientIDs[identity.ProviderGitHub] = cfg.OAuthClientID
		}
	}
	return providers, clientIDs
}

// configuredIdentityProviders is the SINGLE enumeration every "which forges
// can authenticate somebody" caller goes through — discovery, the token
// mint's provider selection, and anything added later. No handler may range
// over cfg.IdentityProviders directly (E66.4 / #2392, binding constraint 8).
//
// It excludes two shapes. (1) A provider identity.IsConfigured reports false
// for: a nil interface, a typed-nil concrete provider, or the
// deny-by-default *identity.NoOpIdentityProvider, which is installed
// precisely BECAUSE no forge is configured and so must never be enumerated
// as one. (2) An entry with no DEVICE client id: discovery exists to tell
// the CLI which id to drive the device flow with, so a provider it cannot
// drive is not advertised. Both exclusions are deliberate redundancy against
// the seeding-order layer in New.
func (s *Server) configuredIdentityProviders() map[string]identity.IdentityProvider {
	out := make(map[string]identity.IdentityProvider, len(s.cfg.IdentityProviders))
	for name, p := range s.cfg.IdentityProviders {
		if !identity.IsConfigured(p) {
			continue
		}
		if s.cfg.IdentityDeviceClientIDs[name] == "" {
			continue
		}
		out[name] = p
	}
	return out
}

// configuredIdentityProviderNames returns the configured provider names in a
// DETERMINISTIC order — github, then gitlab, then any other name sorted — so
// the discovery response and its legacy first-entry mirror are stable across
// requests rather than following Go's randomized map iteration.
func (s *Server) configuredIdentityProviderNames() []string {
	configured := s.configuredIdentityProviders()
	names := make([]string, 0, len(configured))
	for _, preferred := range []string{identity.ProviderGitHub, identity.ProviderGitLab} {
		if _, ok := configured[preferred]; ok {
			names = append(names, preferred)
			delete(configured, preferred)
		}
	}
	rest := make([]string, 0, len(configured))
	for name := range configured {
		rest = append(rest, name)
	}
	sort.Strings(rest)
	return append(names, rest...)
}

// resolveTrainDepth returns base's effective merge-train depth (ADR-150 D1,
// #5645), reading the declaration from runRow's admission spec. It is the hook
// the candidate builder (#5648) calls; it never fails.
func (s *Server) resolveTrainDepth(ctx context.Context, base mergequeue.Base, runRow *run.Run) mergequeue.EffectiveDepth {
	return s.trainDepth.Resolve(ctx, trainDepthRequestForRun(base, runRow))
}

// identityProviderFor resolves a provider name through the same filtered
// enumeration, so an unconfigured or NoOp-backed name is reported missing
// rather than handed back as a provider that denies everything.
func (s *Server) identityProviderFor(provider string) (identity.IdentityProvider, bool) {
	p, ok := s.configuredIdentityProviders()[provider]
	return p, ok
}

// trainState is the speculative train's per-Server state (#5648, S8
// in-process residuals): the pending branch-deletion set, and per base the
// last confirmed DepthSignal with its two-read confirmation state (R7).
type trainState struct {
	pending *TrainPendingSet
	// forge is a TEST-ONLY override of the train's forge (nil: cfg.GitHub).
	forge trainForge

	mu      sync.Mutex
	signals map[mergequeue.Base]*depthSignalState
}

// depthSignalState is one base's confirmation state: the confirmed signal
// and, while a change is unconfirmed, the candidate signal seen once.
type depthSignalState struct {
	confirmed mergequeue.DepthSignal
	pending   *mergequeue.DepthSignal
}

// depthSignalDecision is observeDepthSignal's verdict for one read.
type depthSignalDecision struct {
	// Rebuild: the change is confirmed; the caller calls Rebuild(depth_changed).
	Rebuild bool
	// HoldBuild: a change is unconfirmed; the caller builds nothing and
	// starts no pass this pump, and invalidates nothing.
	HoldBuild bool
}

func newTrainState(pending *TrainPendingSet) *trainState {
	if pending == nil {
		pending = NewTrainPendingSet()
	}
	return &trainState{pending: pending, signals: map[mergequeue.Base]*depthSignalState{}}
}

// tracked reports whether base holds a depth signal (it was train-tracked
// earlier in this process).
func (t *trainState) tracked(base mergequeue.Base) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.signals[base]
	return ok
}

// observeDepthSignal applies one read of base's DepthSignal (R7 damping):
//
//   - the first read is recorded as confirmed; nothing rebuilds;
//   - a read equal to the confirmed signal clears any unconfirmed change
//     (recovery rebuilds nothing);
//   - a Depth change from READABLE inputs (any changed input other than
//     ProtectionUnreadable / TrainStateUnreadable, e.g. a capability_absent
//     or stop clamp to 1) rebuilds at once;
//   - any other change (only the unreadable inputs changed, or inputs changed
//     at the same Depth) is unconfirmed until the SAME signal is read on two
//     consecutive reads: the first answers HoldBuild, the second Rebuild.
func (t *trainState) observeDepthSignal(base mergequeue.Base, sig mergequeue.DepthSignal) depthSignalDecision {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.signals[base]
	if !ok {
		t.signals[base] = &depthSignalState{confirmed: sig}
		return depthSignalDecision{}
	}
	if sig == st.confirmed {
		st.pending = nil
		return depthSignalDecision{}
	}
	if sig.Depth != st.confirmed.Depth && !onlyUnreadableChanged(st.confirmed.Inputs, sig.Inputs) { // readable depth change: immediate
		st.confirmed, st.pending = sig, nil
		return depthSignalDecision{Rebuild: true}
	}
	if st.pending != nil && *st.pending == sig { // second consecutive read confirms
		st.confirmed, st.pending = sig, nil
		return depthSignalDecision{Rebuild: true}
	}
	st.pending = &sig
	return depthSignalDecision{HoldBuild: true}
}

// forgetDepthSignal drops base's confirmation state (it left train tracking).
func (t *trainState) forgetDepthSignal(base mergequeue.Base) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.signals, base)
}

// onlyUnreadableChanged reports whether a and b differ ONLY in the
// unreadable inputs (ProtectionUnreadable, TrainStateUnreadable).
func onlyUnreadableChanged(a, b mergequeue.DepthInputs) bool {
	a.ProtectionUnreadable, b.ProtectionUnreadable = false, false
	a.TrainStateUnreadable, b.TrainStateUnreadable = false, false
	return a == b
}
