package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

// routeRegistrar is the one ServeMux method registerRoutes uses.
// *http.ServeMux satisfies it, so buildHandler passes the real mux
// unchanged. The seam exists so the account-isolation route sweep
// (route_account_sweep_test.go, #4211) can enumerate every registered
// pattern with a recorder. A route must therefore be registered inside
// registerRoutes and NOT directly on the mux in buildHandler: a route
// mounted anywhere else escapes the sweep.
type routeRegistrar interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// registerRoutes wires every endpoint onto mux. Method-aware patterns
// require Go 1.22+ ServeMux. Add new routes here as handlers land
// per docs/api/v0.openapi.yaml.
func (s *Server) registerRoutes(mux routeRegistrar) {
	// Run/stage/concern routes are wrapped with the tiered account-ownership
	// middleware (ADR-057 / E44.5, #1829): readAccess (GET run/stage/gate
	// views — ownership only), memberWrite (operator-decision writes), and
	// adminWrite (destructive/admin sub-actions). The wrapper resolves the
	// route's run WITH its account and enforces caller.AccountID ==
	// run.AccountID (untenanted run = allowed), plus cookie role-bounding on
	// the write tiers. It falls through to the handler unchanged when the run
	// can't be resolved, so 503/400/404 surfaces are untouched. Non-run routes
	// below are left as-is. The tier of each write route encodes the
	// operator's admin-vs-member founder decision, visible here for review.
	mux.HandleFunc("GET /healthz", s.handleHealth)
	// Readiness (#5224 G7): public like /healthz, but it pings the database
	// (coalesced and cached, readyz.go) and answers 503 when it is down or
	// not configured. /healthz stays liveness-only.
	mux.HandleFunc("GET /readyz", s.handleReady)
	// The MCP surface (ADR-076 slice 2, #2390). All three streamable-HTTP
	// legs are registered — POST (client->server messages), GET (the
	// server->client stream) and DELETE (session termination) — so every
	// leg lands on handleMCP and its refusal ladder rather than falling
	// through to a bare 404 that would misreport a disabled route.
	//
	// The route is bearer-authenticated and loopback-only per ADR-033
	// until slice 3 (#2391) adds spec-OAuth. Honest consequence of the
	// stateless transport mode this handler uses (see newMCPHandler): GET
	// answers the SDK's spec-legal 405 with `Allow: POST` and DELETE is a
	// 204 no-op, because a stateless server holds no session to stream
	// from or tear down. #2390 was amended to withdraw the standalone-SSE
	// and session-teardown requirement — the per-request bearer binding
	// stateless makes literal is the more important property, and no
	// registered fishhawk_* tool issues a server->client request today.
	mux.HandleFunc("POST /mcp", s.handleMCP)
	mux.HandleFunc("GET /mcp", s.handleMCP)
	mux.HandleFunc("DELETE /mcp", s.handleMCP)
	// OAuth 2.1 authorization server (ADR-076 slice 3, #2436). An
	// unconfigured/misconfigured deployment answers all four with the
	// handler's own 503 oauth_as_unconfigured body.
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleOAuthASMetadata)
	// RFC 9728 Protected Resource Metadata (ADR-076 slice 3, #2391): the bare
	// well-known path plus its RFC 9728 §3.1 path-suffixed sibling (the
	// {resource_path...} multi-segment wildcard is Go 1.22+ ServeMux syntax).
	// Both GET, so csrfSafeMethod already skips CSRF. A disabled/misconfigured
	// AS answers the handler's own 503 oauth_as_unconfigured body.
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleOAuthPRM)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{resource_path...}", s.handleOAuthPRMSuffixed)
	mux.HandleFunc("GET /v0/oauth/authorize", s.handleOAuthAuthorize)
	mux.HandleFunc("POST /v0/oauth/authorize", s.handleOAuthConsent)
	// The token route is CSRF-EXEMPT (csrf.go) while the authorize POST above
	// is NOT: the token endpoint is non-cookie, form-encoded, public-client and
	// refuses any Authorization header, so exempting it cannot open a
	// browser-driven path; the consent POST is cookie-authenticated and stays
	// enforced via the form-field fallback.
	mux.HandleFunc("POST /v0/oauth/token", s.handleOAuthToken)
	mux.HandleFunc("GET /v0/runs", s.handleListRuns)
	mux.HandleFunc("POST /v0/runs", s.handleCreateRun)
	mux.HandleFunc("GET /v0/runs/{run_id}", s.requireRunAccount(readAccess, s.handleGetRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/cancel", s.requireRunAccount(adminWrite, s.handleCancelRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/recover", s.requireRunAccount(adminWrite, s.handleRecoverRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/redrive", s.requireRunAccount(adminWrite, s.handleRedriveChild))
	mux.HandleFunc("POST /v0/runs/{run_id}/revive", s.requireRunAccount(adminWrite, s.handleReviveRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/reset-branch", s.requireRunAccount(adminWrite, s.handleResetRunBranch))
	mux.HandleFunc("POST /v0/runs/{run_id}/rebase-branch", s.requireRunAccount(adminWrite, s.handleRebaseRunBranch))
	mux.HandleFunc("POST /v0/runs/{run_id}/consolidate", s.requireRunAccount(memberWrite, s.handleConsolidateRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/integrate-wave", s.requireRunAccount(memberWrite, s.handleIntegrateWave))
	mux.HandleFunc("POST /v0/runs/{run_id}/vouch-commit", s.requireRunAccount(memberWrite, s.handleVouchCommit))
	mux.HandleFunc("POST /v0/runs/{run_id}/publish-pull-request", s.requireRunAccount(memberWrite, s.handlePublishPullRequest))
	mux.HandleFunc("POST /v0/runs/{run_id}/retrigger-ci", s.requireRunAccount(memberWrite, s.handleRetriggerCI))
	mux.HandleFunc("POST /v0/runs/{run_id}/merge", s.requireRunAccount(memberWrite, s.handleMergeRun))
	mux.HandleFunc("POST /v0/runs/{run_id}/acceptance-arbitration", s.requireRunAccount(memberWrite, s.handleAcceptanceArbitration))
	// Escape record + close (E94.3 / #4694, ADR-117 D3 + A1). The outer
	// wrapper answers an anonymous caller 401 BEFORE the ownership check.
	mux.HandleFunc("POST /v0/runs/{run_id}/escapes", s.escapeRequireAuthenticated(s.requireRunAccount(memberWrite, s.handleRecordEscape)))
	// #3925: the operator resume verb for a stopped split-proposal filing; the
	// authentication-first wrapper answers an anonymous caller 401 before
	// requireRunAccount could answer 403.
	mux.HandleFunc("POST /v0/runs/{run_id}/split-filing/resume", s.splitFilingResumeRequireAuthenticated(s.requireRunAccount(memberWrite, s.handleResumeSplitFiling)))
	// Per-entry grooming disposition capture + read-back (E54.30 / #2843).
	// CAPTURE is operator-only (the handler refuses a run-bound agent token AND
	// a delegated operator-agent token); the READ-BACK needs read access only.
	mux.HandleFunc("POST /v0/runs/{run_id}/grooming-dispositions", s.requireRunAccount(memberWrite, s.handleRecordGroomingDispositions))
	mux.HandleFunc("GET /v0/runs/{run_id}/grooming-dispositions", s.requireRunAccount(readAccess, s.handleListGroomingDispositions))
	// Per-finding upkeep dispositions (#3923): captain-only capture, read-access read-back.
	mux.HandleFunc("POST /v0/runs/{run_id}/upkeep-dispositions", s.requireRunAccount(memberWrite, s.handleRecordUpkeepDispositions))
	mux.HandleFunc("GET /v0/runs/{run_id}/upkeep-dispositions", s.requireRunAccount(readAccess, s.handleListUpkeepDispositions))
	// Per-draft comms dispositions (#4016): captain-only capture (write:approvals,
	// operator-only ladder) and the read-access dispositions view, beside the
	// upkeep pair. Contract: docs/spec/comms-report-v1.md § "Dispositions".
	mux.HandleFunc("POST /v0/runs/{run_id}/comms-dispositions", s.requireRunAccount(memberWrite, s.handleRecordCommsDispositions))
	mux.HandleFunc("GET /v0/runs/{run_id}/comms-dispositions", s.requireRunAccount(readAccess, s.handleListCommsDispositions))
	mux.HandleFunc("POST /v0/runs/{run_id}/auto-drive", s.requireRunAccount(memberWrite, s.handleAutoDrive))
	mux.HandleFunc("POST /v0/runs/{run_id}/auto-drive/acts", s.requireRunAccount(memberWrite, s.handleAutoDriveRecordAct))
	// Operator per-run dispatch hold (E110.50 / #5486): set or clear a hold
	// the host-dispatch marker enforces for the run and its decomposition
	// descendants (run_dispatch_hold.go). memberWrite: a delegated operator
	// agent is admitted, since a hold grants no gate act.
	mux.HandleFunc("POST /v0/runs/{run_id}/dispatch-hold", s.requireRunAccount(memberWrite, s.handleRunDispatchHold))
	// On-demand orphaned-review recovery (#2712): the same per-run helper the
	// boot sweep runs, reachable without restarting the daemon. adminWrite
	// mirrors the sibling recovery verb reap-failure.
	mux.HandleFunc("POST /v0/runs/{run_id}/reviews/reconcile", s.requireRunAccount(adminWrite, s.handleReconcileRunReviews))
	// Operator re-run of a failed implement-review round (#4219): re-dispatches
	// the run's latest round when it settled with zero verdicts. Operator-only,
	// adminWrite like the sibling reconcile verb.
	mux.HandleFunc("POST /v0/runs/{run_id}/reviews/rerun", s.requireRunAccount(adminWrite, s.handleRerunReview))
	mux.HandleFunc("GET /v0/runs/{run_id}/stages", s.requireRunAccount(readAccess, s.handleListRunStages))
	mux.HandleFunc("GET /v0/runs/{run_id}/stages/{stage_id}", s.requireRunAccount(readAccess, s.handleGetRunStage))
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/reap-failure", s.requireRunAccount(adminWrite, s.handleReapStageFailure))
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch", s.requireRunAccount(memberWrite, s.handleHostDispatchStage))
	mux.HandleFunc("POST /v0/runs/{run_id}/stages/{stage_id}/progress", s.requireRunAccount(memberWrite, s.handleReportStageProgress))
	mux.HandleFunc("GET /v0/runs/{run_id}/audit", s.requireRunAccount(readAccess, s.handleListRunAudit))
	mux.HandleFunc("GET /v0/runs/{run_id}/gate-view", s.requireRunAccount(readAccess, s.handleGetRunGateView))
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-overlap", s.requireRunAccount(readAccess, s.handleGetRunScopeOverlap))
	mux.HandleFunc("GET /v0/runs/{run_id}/campaign-pending-amendments", s.requireRunAccount(readAccess, s.handleGetRunCampaignPendingAmendments))
	mux.HandleFunc("GET /v0/runs/{run_id}/budget", s.requireRunAccount(readAccess, s.handleGetRunBudget))
	mux.HandleFunc("GET /v0/runs/{run_id}/cache-efficiency", s.requireRunAccount(readAccess, s.handleGetRunCacheEfficiency))
	mux.HandleFunc("POST /v0/runs/{run_id}/external-usage", s.requireRunAccount(memberWrite, s.handleReportOperatorUsage))
	mux.HandleFunc("GET /v0/runs/{run_id}/cost", s.requireRunAccount(readAccess, s.handleGetRunCost))
	mux.HandleFunc("GET /v0/runs/{run_id}/latency", s.requireRunAccount(readAccess, s.handleGetRunLatency))
	mux.HandleFunc("GET /v0/runs/{run_id}/diagnostics", s.requireRunAccount(readAccess, s.handleGetRunDiagnostics))
	mux.HandleFunc("POST /v0/runs/{run_id}/product-reports", s.requireRunAccount(memberWrite, s.handleFileProductReport))
	mux.HandleFunc("GET /v0/runs/{run_id}/status-comment", s.requireRunAccount(readAccess, s.handleGetStatusComment))
	mux.HandleFunc("POST /v0/runs/{run_id}/status-comment", s.requireRunAccount(memberWrite, s.handlePostStatusComment))
	mux.HandleFunc("GET /v0/audit", s.handleListGlobalAudit)
	// Cross-run attention queue (E40.1 / #1713): account-scoped, non-run-scoped
	// read — narrowing is inside the handler, like GET /v0/runs.
	mux.HandleFunc("GET /v0/attention", s.handleListAttention)
	// Work list (E40.22 / #6522): read-only, non-run-scoped, narrowed inside
	// the handler with the attention queue's scope and filters.
	mux.HandleFunc("GET /v0/work", s.handleListWork)
	// Restart blockers (E83.30 / #3974): read-only, non-run-scoped; anonymous
	// accepted like GET /v0/runs, so scripts/dev reload/post-merge can ask it
	// with no token. Narrowing is inside the handler.
	mux.HandleFunc("GET /v0/restart-blockers", s.handleListRestartBlockers)
	// "Since you last looked" digest (E75.6 / #3734): GET never writes;
	// mark-read appends digest_marked_read BEFORE advancing the watermark.
	mux.HandleFunc("GET /v0/digest", s.handleGetDigest)
	mux.HandleFunc("POST /v0/digest/mark-read", s.handleDigestMarkRead)
	// Captain record (E76.2 / #3765, ADR-083 #3751): GET never writes; each
	// verb appends one global-chain entry atomically via captain.Store.Apply.
	mux.HandleFunc("GET /v0/captain", s.handleGetCaptain)
	mux.HandleFunc("POST /v0/captain/offer", s.handleCaptainOffer)
	mux.HandleFunc("POST /v0/captain/withdraw", s.handleCaptainWithdraw)
	mux.HandleFunc("POST /v0/captain/accept", s.handleCaptainAccept)
	mux.HandleFunc("POST /v0/captain/relinquish", s.handleCaptainRelinquish)
	mux.HandleFunc("POST /v0/captain/claim", s.handleCaptainClaim)
	// Repository all stop (ADR-151 D5, E116.1 / #5710): GET never writes; each
	// verb appends one global-chain row via allstop.Store.Apply. The verbs sit
	// on the ordinary write path (their own credential ladder,
	// allStopVerbGuard), not adminWrite (ADR-148 D5).
	mux.HandleFunc("GET /v0/all-stop", s.handleGetAllStop)
	mux.HandleFunc("POST /v0/all-stop/engage", s.handleAllStopEngage)
	mux.HandleFunc("POST /v0/all-stop/release", s.handleAllStopRelease)
	// Crew messages (E77.3 / #3737, ADR-081 D4): send with a server-derived
	// sender role; reads return ONLY the prompt-rendered form and apply the
	// send's run-bound gate; respond is a refusal ladder (in-process
	// responder only); the escalation decision is captain-only, and so is
	// converting a finding into a concern (E77.7 / #3741).
	mux.HandleFunc("POST /v0/crew-messages", s.handleSendCrewMessage)
	mux.HandleFunc("GET /v0/crew-messages", s.handleListCrewMessages)
	mux.HandleFunc("GET /v0/crew-messages/{sequence}", s.handleGetCrewMessage)
	mux.HandleFunc("POST /v0/crew-messages/{sequence}/respond", s.handleRespondCrewMessage)
	mux.HandleFunc("POST /v0/crew-messages/{sequence}/escalation-decision", s.handleDecideCrewEscalation)
	mux.HandleFunc("POST /v0/crew-messages/{sequence}/convert-to-concern", s.handleConvertCrewFindingToConcern)
	// ADR-159 D2/D3/D5 captain-request routes (#5934, captain_request*.go).
	// Every {id} route takes the ?repository= qualifier and answers one fixed
	// 404 for an unknown, mismatched, cross-account or invisible request.
	mux.HandleFunc("POST /v0/captain-requests", s.handleRaiseCaptainRequest)
	mux.HandleFunc("GET /v0/captain-requests", s.handleListCaptainRequests)
	mux.HandleFunc("GET /v0/captain-requests/{id}", s.handleGetCaptainRequest)
	mux.HandleFunc("POST /v0/captain-requests/{id}/answer", s.handleAnswerCaptainRequest)
	mux.HandleFunc("POST /v0/captain-requests/{id}/withdraw", s.handleWithdrawCaptainRequest)
	mux.HandleFunc("POST /v0/captain-requests/{id}/dismiss", s.handleDismissCaptainRequest)
	// Specialist jobs (ADR-097 D2/D6, E85.9 / #4300): not run-scoped (the
	// subject may be a run, a campaign or a head SHA), so each handler scopes
	// by the caller's account through the store. The result route writes only
	// specialist_jobs and the audit chain. specialist_job.go.
	mux.HandleFunc("POST /v0/specialist-jobs", s.handleRequestSpecialistJob)
	mux.HandleFunc("GET /v0/specialist-jobs/{job_id}", s.handleGetSpecialistJob)
	mux.HandleFunc("POST /v0/specialist-jobs/{job_id}/admission", s.handleAdmitSpecialistJob)
	mux.HandleFunc("POST /v0/specialist-jobs/{job_id}/result", s.handleSpecialistJobResult)
	// First-officer seat lifecycle (ADR-089 D1/D2, E85.6 / #4148): the
	// captain attaches (token returned once), reads and retires an anchor's
	// seat. Not run-scoped (the anchor may be a campaign), so each handler
	// enforces the anchor's account itself. first_officer_seat.go.
	mux.HandleFunc("POST /v0/first-officer-seats", s.handleAttachFirstOfficerSeat)
	mux.HandleFunc("GET /v0/first-officer-seats", s.handleGetFirstOfficerSeat)
	mux.HandleFunc("POST /v0/first-officer-seats/retire", s.handleRetireFirstOfficerSeat)
	// Officer-of-the-watch seat (ADR-151 D1/D2, E116.2 / #5711): watch_seat.go.
	mux.HandleFunc("POST /v0/watch-seats", s.handleAttachWatchSeat)
	mux.HandleFunc("GET /v0/watch-seats", s.handleGetWatchSeat)
	mux.HandleFunc("POST /v0/watch-seats/retire", s.handleRetireWatchSeat)
	// Handover brief (E76.4 / #3767): composed on demand from the digest,
	// captain record, campaign/run reads and the cached-spec delegation view;
	// never writes.
	mux.HandleFunc("GET /v0/handover-brief", s.handleGetHandoverBrief)
	// Scheduler visibility (E79.1 / #3725): read-only report of each
	// scheduled workflow's window, next due time and last outcome. Repo
	// visibility is a point-read DENY inside the handler, applied BEFORE the
	// nil-source enabled:false answer (schedules.go).
	mux.HandleFunc("GET /v0/schedules", s.handleGetSchedules)
	// Host-dispatcher heartbeat (#5489, ADR-104 Amendment A2): the dispatcher's
	// per-tick state snapshot, upserted per (token account, subject host). Not
	// run-scoped, so the run account sweep does not apply; the handler takes
	// the host from the host-dispatcher/<host> subject and the account from the
	// token, never from the body (host_dispatcher_heartbeat.go).
	mux.HandleFunc("POST /v0/host-dispatchers/heartbeat", s.handleHostDispatcherHeartbeat)
	// Governing host limits (#5615, ADR-094 A5 item 3): the marker's ladder
	// for the caller's account, gated like campaignAmendmentsReadable
	// (host_capacity_read.go).
	mux.HandleFunc("GET /v0/host-dispatchers/{host}/capacity", s.handleGetHostCapacity)
	mux.HandleFunc("GET /v0/audit/export", s.handleAuditExport)
	mux.HandleFunc("GET /v0/audit/export.csv", s.handleAuditExportCSV)
	mux.HandleFunc("GET /v0/reports/agent-changes", s.handleAgentChangesReport)
	mux.HandleFunc("GET /v0/reports/agent-changes.md", s.handleAgentChangesReportMarkdown)
	mux.HandleFunc("GET /v0/releases/notes/preview", s.handleReleaseNotesPreview)
	mux.HandleFunc("POST /v0/releases/notes", s.handleReleaseNotesPersist)
	mux.HandleFunc("POST /v0/releases/cut", s.handleReleaseCut)
	mux.HandleFunc("POST /v0/releases/publish", s.handleReleasePublish)
	mux.HandleFunc("GET /v0/campaigns", s.handleListCampaigns)
	mux.HandleFunc("POST /v0/campaigns", s.handleCreateCampaign)
	// The non-mutating dry run of the create above (#3647). net/http's
	// ServeMux gives a literal segment precedence over a wildcard, so this
	// does not conflict with the POST /v0/campaigns/{campaign_id}/... patterns
	// below; it is registered here for readability, not for precedence.
	mux.HandleFunc("POST /v0/campaigns/preview", s.handlePreviewCampaign)
	mux.HandleFunc("GET /v0/campaigns/{campaign_id}", s.handleGetCampaign)
	mux.HandleFunc("GET /v0/campaigns/{campaign_id}/items", s.handleListCampaignItems)
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/items", s.handleAppendCampaignItems)
	// E86.95 / #4512: the audited, operator-only edge-drop verb.
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/drop-dependencies", s.handleDropCampaignDependencies)
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/hotfix", s.handleCampaignHotfix)
	mux.HandleFunc("GET /v0/campaigns/{campaign_id}/status", s.handleGetCampaignStatus)
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/runs", s.handleStartCampaignItemRun)
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/resume", s.handleResumeCampaign)
	mux.HandleFunc("POST /v0/campaigns/{campaign_id}/cancel", s.handleCancelCampaign)
	mux.HandleFunc("POST /v0/refinement/sessions", s.handleCreateRefinementSession)
	mux.HandleFunc("GET /v0/refinement/sessions/{session_id}", s.handleGetRefinementSession)
	mux.HandleFunc("PATCH /v0/refinement/sessions/{session_id}/draft", s.handlePatchRefinementDraft)
	mux.HandleFunc("POST /v0/refinement/sessions/{session_id}/decision", s.handleDecideRefinementSession)
	mux.HandleFunc("POST /v0/refinement/sessions/{session_id}/file", s.handleFileRefinementSession)
	// A first-officer seat is refused by subject before the handler (E85.6 /
	// #4148), as the named refusal ahead of the handler's own write:runs check
	// on non-run-bound bearers (#4481).
	mux.HandleFunc("POST /v0/work-items", s.refuseFirstOfficerTrackerWrite(s.handleFileWorkItem))
	// The non-mutating intake preview of the filing above (#3774): the same
	// prelude and conventions/intake core, never provider.File, no audit. A
	// literal path segment, so it does not collide with POST /v0/work-items.
	mux.HandleFunc("POST /v0/work-items/preview", s.handlePreviewWorkItem)
	mux.HandleFunc("GET /v0/calibration", s.handleGetCalibration)
	// Precedent query (E75.3 / #3731): account-scoped, non-run-scoped read,
	// same posture as GET /v0/attention and GET /v0/calibration — the account
	// narrowing and the repo-visibility DENY are inside the handler
	// (precedent.go), because the repository is a query PARAMETER rather than a
	// path segment a wrapper could resolve a run from.
	mux.HandleFunc("GET /v0/precedent", s.handleGetPrecedent)
	// Repo dashboard rollups (E40.3 / #1714): read-only, same posture as
	// GET /v0/calibration; repo visibility is enforced inside each handler
	// (repoDashPrelude -> repoVisibleOr403), point-read DENY.
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/throughput", s.handleGetRepoThroughput)
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/health", s.handleGetRepoHealth)
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/economics", s.handleGetRepoEconomics)
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/posture", s.handleGetRepoPosture)
	// Per-workflow delegation read (E76.1 / #3747): the resolved autonomy
	// matrix and escalation ceilings for each workflow, from the spec at a ref,
	// without a run. Same posture as the rollups above — repoDashPrelude owns
	// the visibility DENY (delegation_view.go).
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/delegation", s.handleGetRepoDelegation)
	// Delegation confirmation on handover (E76.5 / #3768, ADR-083 rule 7):
	// the GET never writes; confirm/lower append one global-chain entry under
	// the captain record's lock, and lower files one autonomy:low work item
	// (delegation_confirm.go).
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/delegation/confirmation", s.handleGetDelegationConfirmation)
	mux.HandleFunc("POST /v0/repos/{owner}/{name}/delegation/confirm", s.handleDelegationConfirm)
	mux.HandleFunc("POST /v0/repos/{owner}/{name}/delegation/lower", s.handleDelegationLower)
	// Per-base merge-queue read (ADR-093 slice 1, E87.4 / #4295): scoped to
	// the caller's account; run-bound tokens refused, read:audit required, and
	// the repo-visibility point-read DENY inside the handler
	// (merge_queue_read.go).
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/merge-queue", s.handleGetMergeQueue)
	// Operator merge window (ADR-156, E115.18 / #5753): open and release a
	// window for one run-less pull request on a base. write:runs, run-bound
	// tokens refused, the cookie member-write bound and the repo-visibility
	// DENY inside the handlers; not on the watch-seat allow-list
	// (merge_window_handlers.go).
	mux.HandleFunc("POST /v0/repos/{owner}/{name}/merge-windows", s.handleOpenMergeWindow)
	mux.HandleFunc("POST /v0/repos/{owner}/{name}/merge-windows/{window_id}/release", s.handleReleaseMergeWindow)
	// Watch status (ADR-151 D3, #5712): one side-effect-free read of the
	// repository's campaigns, runs, holds, queue and stranded stages
	// (watch_status.go).
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/watch-status", s.handleGetWatchStatus)
	// Watch events (ADR-151 D3, #5716): the repository's audit-backed
	// changes after an opaque cursor, at least once, plus never-replayed
	// heartbeat snapshots (watch_events.go).
	mux.HandleFunc("GET /v0/repos/{owner}/{name}/watch-events", s.handleGetWatchEvents)
	mux.HandleFunc("GET /v0/acceptance-triage/stats", s.handleGetAcceptanceTriageStats)
	// Dev-only seeded-fixture surface (E72.2 / #3326): registered ONLY
	// when a DevFixtures applier is configured, so a production server
	// answers the router's 404 on every path. Each route is loopback-only.
	// No csrfExemptPath entry: the routes are called credential-less and
	// the csrf middleware passes a session-less identity (devfixtures.go).
	if s.cfg.DevFixtures != nil {
		mux.HandleFunc("GET /v0/dev/fixtures", s.devLoopbackOnly(s.handleDevListFixtures))
		mux.HandleFunc("POST /v0/dev/fixtures", s.devLoopbackOnly(s.handleDevApplyFixture))
		mux.HandleFunc("POST /v0/dev/sign", s.devLoopbackOnly(s.handleDevSign))
	}
	// Dev-only stub-forge control surface (E72.3 / #3327): registered ONLY
	// when an in-process stub forge is configured, same absent-not-disabled
	// posture and loopback-only wrap as the fixture surface (devforge.go).
	if s.cfg.DevStubForge != nil {
		mux.HandleFunc("GET /v0/dev/forge", s.devLoopbackOnly(s.handleDevForgeSnapshot))
		mux.HandleFunc("DELETE /v0/dev/forge", s.devLoopbackOnly(s.handleDevForgeReset))
		mux.HandleFunc("GET /v0/dev/forge/issues", s.devLoopbackOnly(s.handleDevForgeGetIssue))
		mux.HandleFunc("POST /v0/dev/forge/issues", s.devLoopbackOnly(s.handleDevForgeSeedIssue))
		mux.HandleFunc("POST /v0/dev/forge/pulls", s.devLoopbackOnly(s.handleDevForgeSeedPull))
		mux.HandleFunc("POST /v0/dev/forge/deliveries", s.devLoopbackOnly(s.handleDevForgeDeliver))
	}
	mux.HandleFunc("POST /v0/runs/{run_id}/signing-key", s.requireRunAccount(adminWrite, s.handleIssueSigningKey))
	mux.HandleFunc("POST /v0/runs/{run_id}/trace", s.requireRunAccount(memberWrite, s.handleShipTrace))
	mux.HandleFunc("POST /v0/runs/{run_id}/plan", s.requireRunAccount(memberWrite, s.handleShipPlan))
	mux.HandleFunc("POST /v0/runs/{run_id}/pull-request", s.requireRunAccount(memberWrite, s.handleShipPullRequest))
	mux.HandleFunc("POST /v0/runs/{run_id}/deployment", s.requireRunAccount(memberWrite, s.handleShipDeployment))
	mux.HandleFunc("POST /v0/runs/{run_id}/deployment/rollback", s.requireRunAccount(adminWrite, s.handleRollbackDeployment))
	mux.HandleFunc("POST /v0/runs/{run_id}/acceptance", s.requireRunAccount(memberWrite, s.handleShipAcceptance))
	mux.HandleFunc("POST /v0/runs/{run_id}/acceptance/transcript", s.requireRunAccount(memberWrite, s.handleShipAcceptanceTranscript))
	mux.HandleFunc("POST /v0/runs/{run_id}/installation-token", s.requireRunAccount(adminWrite, s.handleIssueInstallationToken))
	mux.HandleFunc("POST /v0/runs/{run_id}/mcp-token", s.requireRunAccount(adminWrite, s.handleIssueMCPToken))
	mux.HandleFunc("POST /v0/runs/{run_id}/plan-defects", s.requireRunAccount(memberWrite, s.handlePlanDefect))
	mux.HandleFunc("POST /v0/runs/{run_id}/scope-amendments", s.requireRunAccount(memberWrite, s.handleRequestScopeAmendment))
	mux.HandleFunc("GET /v0/runs/{run_id}/scope-amendments", s.requireRunAccount(readAccess, s.handleListScopeAmendments))
	mux.HandleFunc("POST /v0/runs/{run_id}/scope-amendments/{amendment_id}/decision", s.requireRunAccount(memberWrite, s.handleDecideScopeAmendment))
	mux.HandleFunc("POST /v0/runs/{run_id}/scope-completeness/decision", s.requireRunAccount(memberWrite, s.handleDecideScopeCompleteness))
	// Merge-supersede recovery (E64.2 / #3083): supersede the pair-table-
	// admissible stages a merge left parked and re-run completion. memberWrite
	// mirrors the sibling operator-decision writes — it is a RECOVERY verb, not
	// a destructive one: it refuses unless the run's PR is observably merged,
	// and the default-deny pair table bounds what it can terminalize.
	// AUTHORIZATION IS TWO GATES, not one: this wrapper enforces account
	// OWNERSHIP at the memberWrite tier, and handleReconcileMerge itself
	// enforces the write:runs SCOPE as its rung 0 (E45.95 / #3635) — the same
	// scope the sibling operator recovery verbs enforce (consolidate,
	// reap-failure, reset-branch, recover). Ownership alone was never the whole
	// gate for these two; until #3635 the scope half was simply missing.
	mux.HandleFunc("POST /v0/runs/{run_id}/reconcile-merge", s.requireRunAccount(memberWrite, s.handleReconcileMerge))
	// Merge-OBSERVATION recovery (E64.32 / #3136): read the run's PR off the
	// forge and, only on a live merged=true answer, append the evidence row
	// reconcile-merge's chain-only gate needs. Same posture as reconcile-merge
	// deliberately, in BOTH halves — requireRunAccount(memberWrite) here and
	// handleRecordMergeObservation's own write:runs rung 0 — because the two are
	// the observe/settle pair and must not diverge in who may call them.
	mux.HandleFunc("POST /v0/runs/{run_id}/record-merge-observation", s.requireRunAccount(memberWrite, s.handleRecordMergeObservation))
	mux.HandleFunc("GET /v0/stages/{stage_id}", s.requireStageAccount(readAccess, s.handleGetStage))
	mux.HandleFunc("GET /v0/stages/{stage_id}/artifacts", s.requireStageAccount(readAccess, s.handleListStageArtifacts))
	mux.HandleFunc("GET /v0/stages/{stage_id}/prompt", s.requireStageAccount(readAccess, s.handleGetStagePrompt))
	mux.HandleFunc("GET /v0/stages/{stage_id}/prompt-render", s.requireStageAccount(readAccess, s.handleGetStagePromptRender))
	mux.HandleFunc("GET /v0/stages/{stage_id}/trace", s.requireStageAccount(readAccess, s.handleGetStageTrace))
	mux.HandleFunc("GET /v0/stages/{stage_id}/checks", s.requireStageAccount(readAccess, s.handleListStageChecks))
	mux.HandleFunc("POST /v0/stages/{stage_id}/approvals", s.requireStageAccount(memberWrite, s.handleSubmitApproval))
	mux.HandleFunc("POST /v0/stages/{stage_id}/clarification", s.requireStageAccount(memberWrite, s.handleAnswerClarification))
	mux.HandleFunc("POST /v0/stages/{stage_id}/revise", s.requireStageAccount(memberWrite, s.handleRevisePlan))
	mux.HandleFunc("POST /v0/stages/{stage_id}/retry", s.requireStageAccount(memberWrite, s.handleRetryStage))
	mux.HandleFunc("POST /v0/stages/{stage_id}/acceptance-admission", s.requireStageAccount(memberWrite, s.handleAcceptanceAdmission))
	mux.HandleFunc("POST /v0/stages/{stage_id}/fixup", s.requireStageAccount(memberWrite, s.handleFixupStage))
	mux.HandleFunc("POST /v0/stages/{stage_id}/concurrency/promote", s.requireStageAccount(memberWrite, s.handlePromoteQueuedStage))
	// Operator promote of a held merge-queue entry (ADR-093 D2/D7, E87.6 /
	// #4297): moves the run's unmarked held entry to the head of its base's
	// line (merge_queue_promote.go).
	mux.HandleFunc("POST /v0/runs/{run_id}/merge-queue/promote", s.requireRunAccount(memberWrite, s.handleMergeQueuePromote))
	// ADR-112 R3 withdraw-intent verb (E87.17 / #4685): settles a YIELDED
	// entry dropped intent_withdrawn so the queue no longer owns the merge
	// (merge_queue_withdraw.go). Same tier and ladder as the promote.
	mux.HandleFunc("POST /v0/runs/{run_id}/merge-queue/withdraw", s.requireRunAccount(memberWrite, s.handleMergeQueueWithdraw))
	// #4101: list a run's (and optionally its decomposition children's) concerns.
	mux.HandleFunc("GET /v0/runs/{run_id}/concerns", s.requireRunAccount(readAccess, s.handleListRunConcerns))
	mux.HandleFunc("POST /v0/runs/{run_id}/concerns/waive", s.requireRunAccount(memberWrite, s.handleBulkWaiveConcerns))
	// E83.53 / #4086: a HUMAN operator resolves routed (addressed_pending)
	// concerns as addressed on operator evidence — the counterpart to the
	// operator_evidence_routed veto.
	mux.HandleFunc("POST /v0/runs/{run_id}/concerns/resolve", s.requireRunAccount(memberWrite, s.handleResolveConcerns))
	// E75.5 / #3733: the captain's answer to a divergence question.
	mux.HandleFunc("POST /v0/runs/{run_id}/divergence/{sequence}/answer", s.requireRunAccount(memberWrite, s.handleAnswerDivergence))
	mux.HandleFunc("POST /v0/concerns/{concern_id}/waive", s.requireConcernAccount(memberWrite, s.handleWaiveConcern))
	mux.HandleFunc("POST /v0/concerns/{concern_id}/defer", s.requireConcernAccount(memberWrite, s.handleDeferConcern))
	// E80.28 / #5229 (ADR-143 A1): propose-and-confirm for a server_check
	// concern. An operator agent records an advisory proposal (it clears
	// nothing; a run-bound token is refused). Confirm and reject are ADR-143 D2
	// verbs: only a human on a Web UI session decides, and both sit under the
	// same CSRF middleware with no exemption (waive_proposal_decide.go).
	mux.HandleFunc("POST /v0/concerns/{concern_id}/waive-proposal", s.requireConcernAccount(memberWrite, s.handleProposeWaive))
	mux.HandleFunc("POST /v0/concerns/{concern_id}/waive-proposal/confirm", s.requireConcernAccount(memberWrite, s.handleConfirmWaiveProposal))
	mux.HandleFunc("POST /v0/concerns/{concern_id}/waive-proposal/reject", s.requireConcernAccount(memberWrite, s.handleRejectWaiveProposal))
	// E94.8 / #4841 (ADR-117 D1 phase 3): a HUMAN relabels a concern's judgement
	// or marks it duplicate_of an earlier concern of its run (label_concern.go).
	mux.HandleFunc("POST /v0/concerns/{concern_id}/label", s.requireConcernAccount(memberWrite, s.handleLabelConcern))
	mux.HandleFunc("GET /v0/artifacts/{artifact_id}", s.handleGetArtifact)
	mux.HandleFunc("GET /v0/tokens", s.handleListTokens)
	mux.HandleFunc("POST /v0/tokens", s.handleCreateToken)
	mux.HandleFunc("GET /v0/tokens/login", s.handleTokenLoginDiscovery)
	mux.HandleFunc("POST /v0/tokens/login", s.handleTokenLoginMint)
	mux.HandleFunc("DELETE /v0/tokens/{token_id}", s.handleRevokeToken)
	mux.HandleFunc("GET /v0/auth/github/login", s.handleGitHubLogin)
	mux.HandleFunc("GET /v0/auth/github/callback", s.handleGitHubCallback)
	mux.HandleFunc("GET /v0/auth/github/manifest-flow-start", s.handleGitHubManifestFlowStart)
	mux.HandleFunc("GET /v0/auth/github/manifest-callback", s.handleGitHubManifestCallback)
	mux.HandleFunc("GET /v0/auth/gitlab/login", s.handleGitLabLogin)
	mux.HandleFunc("GET /v0/auth/gitlab/callback", s.handleGitLabCallback)
	mux.HandleFunc("GET /v0/auth/me", s.handleGetMe)
	// The backend-origin landing page for the callback's membership-gate
	// denial (E44.31 / #2467). The callback's 302 target is RELATIVE, so it
	// resolves against fishhawkd — this route is what makes it resolve. In a
	// same-origin reverse-proxy deployment that routes non-/v0 paths to the
	// SPA, /access-denied reaches the React page instead; both render the
	// same reason enum, so either routing is correct.
	mux.HandleFunc("GET /access-denied", s.handleAccessDenied)
	mux.HandleFunc("GET /v0/onboarding/readiness", s.handleGetOnboardingReadiness)
	// The one directory-routed surface (ADR-062 A2.1, E44.7 / #1831). The
	// handoff-verifying middleware is mounted on the routed path ITSELF, and
	// UNCONDITIONALLY: on a cell with no region configured it refuses a signed
	// request with 503 rather than being absent and silently serving it.
	mux.HandleFunc("GET "+RoutedOnboardingPath, s.withRegionPin(s.handleOnboardingStart))
	mux.HandleFunc("POST /v0/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /webhooks/github", s.handleWebhook)
	mux.HandleFunc("POST /webhooks/gitlab", s.handleWebhookGitLab)
	// The HMAC-authenticated alert ingress (E35.4 / #1601, ADR-053 option A).
	// It takes no bearer token: the per-source HMAC is its only
	// authentication, and it answers 503 alert_trigger_unconfigured until
	// FISHHAWKD_ALERT_SOURCES_FILE is set.
	mux.HandleFunc("POST /v0/triggers/alert", s.handleAlertTrigger)
}

type healthResponse struct {
	Status           string            `json:"status"`
	Version          string            `json:"version"`
	GitSHA           string            `json:"git_sha"`
	MinRunnerVersion string            `json:"min_runner_version"`
	Schemas          map[string]string `json:"schemas"`
	StartNonce       string            `json:"start_nonce,omitempty"`
	// ProcessStart is the RFC3339Nano UTC instant this fishhawkd process
	// booted — the same in-memory marker the orphaned-review reconcile
	// compares audit timestamps against (#1781), published so a CLIENT can
	// make the same comparison (#2712). It is an ADDITIVE SIBLING of
	// start_nonce, not a replacement: the nonce proves listener IDENTITY
	// (#1018) but is opaque and unorderable, while a restart boundary must be
	// COMPARED against an audit entry's timestamp to decide whether the
	// dispatching process is still alive. Omitted when the marker is zero, so
	// a caller can tell "no boundary published" from a real instant rather
	// than decoding a zero time that would compare as before every entry.
	ProcessStart string `json:"process_start,omitempty"`
	// DevMode is true when a dev-only surface is mounted (Config.DevFixtures /
	// Config.DevStubForge — `scripts/dev preview`), advertising that this
	// daemon refuses host-dispatch and stamps forge_writes: deny on prompt
	// responses (E72.13 / #3500). omitempty keeps a production /healthz
	// byte-identical.
	DevMode bool `json:"dev_mode,omitempty"`
	// PushSinks lists the configured push-notification sink KINDS (#2292),
	// e.g. ["webhook","slack","email"]; always present, [] when none. Names
	// ONLY — never a URL, SMTP address, recipient or secret.
	PushSinks []string `json:"push_sinks"`
}

// handleHealth answers liveness probes with a small JSON payload that
// also exposes the running version. Operators rely on the version
// field to confirm a deploy reached this instance. start_nonce echoes
// Config.StartNonce verbatim (omitted when unset) so scripts/dev can
// prove the listener on the port is the daemon it spawned (#1018).
// process_start publishes the boot marker (#2712) so fishhawk_await_review
// can decide whether an in-flight review's dispatching daemon is still the
// one serving this request. dev_mode (omitted when false) advertises the
// E72.13 / #3500 dev-mode posture — see devmode.go. push_sinks names the
// configured push-notification sink kinds (#2292), [] when none.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := healthResponse{
		Status:           "ok",
		Version:          version.Version,
		GitSHA:           version.GitSHA,
		MinRunnerVersion: version.MinRunnerVersion,
		Schemas: map[string]string{
			"plan-standard-v1": plan.EmbeddedSchemaHash(),
			// The grooming_report plan-stage sibling (#2235). Advertised per
			// the AGENTS.md schema-change checklist step 3 so a runner writing
			// grooming reports can detect drift against the backend that
			// validates them.
			"grooming-report-v1": plan.EmbeddedGroomingReportSchemaHash(),
			// The upkeep_report sibling (#3921), advertised by #3923 for the
			// same drift-detection reason.
			"upkeep-report-v1": plan.EmbeddedUpkeepReportSchemaHash(),
			// The comms_report sibling (#4015), advertised by #4016 for the
			// same drift-detection reason.
			"comms-report-v1": plan.EmbeddedCommsReportSchemaHash(),
			"workflow-v0":     spec.EmbeddedSchemaHash(),
			"workflow-v1":     spec.EmbeddedSchemaHashV1(),
			"workflow-v2":     spec.EmbeddedSchemaHashV2(),
		},
		StartNonce: s.cfg.StartNonce,
		DevMode:    s.devModeActive(),
		// SinkNames is nil-safe and returns [] (never null) when unset.
		PushSinks: s.cfg.PushDispatcher.SinkNames(),
	}
	if !s.processStart.IsZero() {
		resp.ProcessStart = s.processStart.UTC().Format(time.RFC3339Nano)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelError, "encode health response",
			slog.String("error", err.Error()),
		)
	}
}
