// Package httpclient is the CLI's typed wrapper around the
// Fishhawk backend HTTP API. It handles auth, request building,
// JSON decoding, and error envelope translation so subcommands
// can call typed methods without touching net/http.
//
// Errors come back as *APIError when the server returned an
// error envelope per docs/api/v0.openapi.yaml's `Error` schema;
// callers can errors.As to inspect the code/message/details.
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Client is the typed Fishhawk API client. Construct via New;
// callers can override HTTP for tests.
type Client struct {
	BaseURL string
	Token   string // optional; sent as Authorization: Bearer <token> when set
	HTTP    *http.Client
}

// New returns a Client with a 60s default timeout. baseURL must
// not have a trailing slash.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: baseURL,
		Token:   token,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

// APIError is the typed form of the OpenAPI error envelope. The
// Code field is what callers switch on; Message is human and may
// drift between versions.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    map[string]any
	// ErrorRef is the 5xx correlation handle (E67.15 / #2587): the backend's
	// error_ref envelope field, equal to the response X-Request-ID. On a 5xx
	// the backend redacts the raw cause out of the body and keeps it only in
	// the operator's server log keyed by this ref, so the CLI surfaces the ref
	// to give an operator a way to correlate. Empty on 4xx / a pre-#2587 backend.
	ErrorRef string
}

func (e *APIError) Error() string {
	var base string
	if e.Code == "" {
		base = fmt.Sprintf("fishhawk: HTTP %d", e.StatusCode)
	} else {
		base = fmt.Sprintf("fishhawk: HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.ErrorRef != "" {
		base += fmt.Sprintf(" (error_ref=%s)", e.ErrorRef)
	}
	return base
}

// errorEnvelope mirrors the wire shape the backend always emits on
// non-2xx responses.
type errorEnvelope struct {
	Error struct {
		Code     string         `json:"code"`
		Message  string         `json:"message"`
		Details  map[string]any `json:"details"`
		ErrorRef string         `json:"error_ref"`
	} `json:"error"`
}

// Run is the CLI-side projection of the OpenAPI Run schema. Field
// names + types match the wire shape verbatim.
type Run struct {
	ID             uuid.UUID  `json:"id"`
	Repo           string     `json:"repo"`
	WorkflowID     string     `json:"workflow_id"`
	WorkflowSHA    string     `json:"workflow_sha"`
	TriggerSource  string     `json:"trigger_source"`
	TriggerRef     *string    `json:"trigger_ref"`
	State          string     `json:"state"`
	ParentRunID    *uuid.UUID `json:"parent_run_id"`
	UpstreamRunID  *uuid.UUID `json:"upstream_run_id,omitempty"`
	DecomposedFrom *uuid.UUID `json:"decomposed_from,omitempty"`
	// ParentRunIDRedacted / DecomposedFromRedacted mirror the backend
	// runResponse flags (E116.48 / #6201): the run HAS that link, but its
	// target is outside this token's visibility, so the server omitted the
	// id. Three states per link: absent (no link), the id (a visible link),
	// the flag (a hidden link). The json tags MUST byte-match the backend or
	// a hidden link decodes as "no link" (the #371 wire-mirror trap).
	ParentRunIDRedacted    bool    `json:"parent_run_id_redacted,omitempty"`
	DecomposedFromRedacted bool    `json:"decomposed_from_redacted,omitempty"`
	PullRequestURL         *string `json:"pull_request_url"`
	RetryAttempt           int     `json:"retry_attempt"`
	MaxRetriesSnapshot     int     `json:"max_retries_snapshot"`
	RunnerKind             string  `json:"runner_kind"`
	// Forge is the run's forge id (`github` | `gitlab`), always present
	// on a backend since E45.46 / #3463; empty from an older backend
	// (consumers default it to github). Tag MUST byte-match the
	// backend's runResponse.
	Forge string `json:"forge,omitempty"`
	// ForgeBaseURL is the GitLab instance root for a gitlab run. The
	// backend populates it ONLY on the single-run GET /v0/runs/{id}
	// (never on the list route), so `runner start` reads the run row
	// via GetRun when it needs the base URL.
	ForgeBaseURL string        `json:"forge_base_url,omitempty"`
	IssueContext *IssueContext `json:"issue_context,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// IssueContext mirrors the OpenAPI shape: the GitHub issue payload
// the CLI fetches via `gh issue view` and ships inline at
// run-create (#415). Stored on the run row so the prompt builder
// reads it without needing a backend-side GitHub fetch.
type IssueContext struct {
	Title    string         `json:"title"`
	Body     string         `json:"body"`
	URL      string         `json:"url"`
	Number   int            `json:"number"`
	Comments []IssueComment `json:"comments,omitempty"`
	// Labels are the issue's label NAMES, projected from `gh issue
	// view --json labels`'s label objects (E53.3 / #2226). They are
	// the producer for the `applies_to` predicate's `labels`
	// criterion, evaluated fail-closed at POST /v0/runs. The json tag
	// MUST byte-match the backend's issueContextPayload or the field
	// is silently dropped on the wire and every labels-declaring
	// workflow rejects (the #371-class wire-mirror trap).
	Labels []string `json:"labels,omitempty"`
}

// IssueComment is one issue comment carried alongside the body in
// IssueContext (#618). Captured at run-create from `gh issue view
// --json comments` so the plan agent sees refinements/decisions
// posted as comments, not just the title+body snapshot.
type IssueComment struct {
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// CreateRunInput is what StartRun marshals into the request body.
// RunnerKind (ADR-022 / #388) is optional; empty omits the field
// from the wire body, letting the backend apply its `github_actions`
// default. The local-runner CLI flow (Phase C / E22) passes "local"
// to mint a run that runs on the operator's workstation.
type CreateRunInput struct {
	Repo          string  `json:"repo"`
	WorkflowID    string  `json:"workflow_id"`
	WorkflowSHA   string  `json:"workflow_sha"`
	TriggerSource string  `json:"trigger_source"`
	TriggerRef    *string `json:"trigger_ref,omitempty"`
	RunnerKind    string  `json:"runner_kind,omitempty"`
	// WorkflowSpec is the YAML bytes of `.fishhawk/workflows.yaml`
	// at the requested workflow_sha, sent inline so the backend
	// can create stages for API-minted runs (#411). The CLI
	// discovers the file locally (auto-walk from --working-dir or
	// explicit --spec-file). Empty falls back to the legacy
	// no-stages create path; useful for integration tests that
	// just want to seed a run row.
	WorkflowSpec string `json:"workflow_spec,omitempty"`
	// IssueContext, when set, carries the title/body/url/number
	// for an issue-triggered run that was minted outside the
	// webhook flow (#415). The CLI shells to `gh issue view` at
	// run-create time and ships the payload inline so the
	// backend's prompt builder doesn't need an installation_id
	// to look up the issue.
	IssueContext *IssueContext `json:"issue_context,omitempty"`
	// BudgetOverride forces the run past a blocking periodic cost
	// budget that is over its limit for the current period (#688 /
	// ADR-030). Ignored when no blocking budget is over. Set by the
	// CLI's `--override-budget` flag.
	BudgetOverride bool `json:"budget_override,omitempty"`
	// AppliesToOverride forces the run past the workflow's
	// `applies_to` routing declaration (E53.3 / #2226) when the
	// change does not satisfy it. AppliesToOverrideReason is
	// REQUIRED alongside it — the backend 400s an override carrying
	// an empty or whitespace-only reason, so the bypass is never
	// unexplained in the audit trail.
	//
	// Set by `run start --applies-to-override` /
	// `--applies-to-override-reason` (E53.11 / #2364). The CLI
	// enforces the required-reason rule locally, before the
	// round-trip, so a reasonless override never reaches the backend.
	AppliesToOverride bool `json:"applies_to_override,omitempty"`
	// AppliesToOverrideReason is the operator's justification for
	// AppliesToOverride. Sent as typed; the backend records it with
	// surrounding whitespace trimmed on the
	// `run_admitted_applies_to_override` audit entry that is the
	// override's source of truth.
	AppliesToOverrideReason string `json:"applies_to_override_reason,omitempty"`
	// UpstreamRunID names the upstream feature_change run whose
	// ci_green / review_merged a standalone deploy-only release
	// run's required_upstream pre-flight gate evaluates (E23.11 /
	// #1417). Distinct from parent_run_id. Set by the CLI's
	// `-upstream-run-id` flag.
	UpstreamRunID *string `json:"upstream_run_id,omitempty"`
	// Forge selects the run's forge (`github` | `gitlab`), E45.46 /
	// #3463. Empty omits the field so the backend derives the forge
	// from the installation registry for the repo owner (default
	// github). `run start` PINS "github" whenever it fetched the issue
	// from github.com via gh, so a github.com-fetched issue is never
	// attached to a gitlab run; explicit always wins over the ladder.
	Forge string `json:"forge,omitempty"`
}

// StartRun calls POST /v0/runs.
func (c *Client) StartRun(ctx context.Context, in CreateRunInput) (*Run, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var run Run
	if err := c.do(ctx, http.MethodPost, "/v0/runs", body, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// GetRun calls GET /v0/runs/{id}.
func (c *Client) GetRun(ctx context.Context, id uuid.UUID) (*Run, error) {
	var run Run
	if err := c.do(ctx, http.MethodGet, "/v0/runs/"+id.String(), nil, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// GetStage calls GET /v0/stages/{id}.
func (c *Client) GetStage(ctx context.Context, id uuid.UUID) (*Stage, error) {
	var stage Stage
	if err := c.do(ctx, http.MethodGet, "/v0/stages/"+id.String(), nil, &stage); err != nil {
		return nil, err
	}
	return &stage, nil
}

// ListRunsFilter scopes a ListRuns call. Empty values are dropped
// from the query string.
type ListRunsFilter struct {
	Repo       string
	WorkflowID string
	State      string
	Limit      int
	Cursor     string
}

// ListRunsResult is the paginated response.
type ListRunsResult struct {
	Items      []Run  `json:"items"`
	NextCursor string `json:"next_cursor"`
}

// ListRuns calls GET /v0/runs with optional filters and cursor.
func (c *Client) ListRuns(ctx context.Context, f ListRunsFilter) (*ListRunsResult, error) {
	q := url.Values{}
	if f.Repo != "" {
		q.Set("repo", f.Repo)
	}
	if f.WorkflowID != "" {
		q.Set("workflow_id", f.WorkflowID)
	}
	if f.State != "" {
		q.Set("state", f.State)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	path := "/v0/runs"
	if encoded := q.Encode(); encoded != "" {
		path = path + "?" + encoded
	}
	var res ListRunsResult
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CancelRun calls POST /v0/runs/{id}/cancel.
func (c *Client) CancelRun(ctx context.Context, id uuid.UUID) (*Run, error) {
	var run Run
	if err := c.do(ctx, http.MethodPost, "/v0/runs/"+id.String()+"/cancel", nil, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// Stage is the CLI-side projection of the OpenAPI Stage schema.
// Field names + types match the wire shape verbatim. The pointer
// fields mirror the OpenAPI `[string, "null"]` shape.
type Stage struct {
	ID              uuid.UUID     `json:"id"`
	RunID           uuid.UUID     `json:"run_id"`
	Sequence        int           `json:"sequence"`
	Type            string        `json:"type"`
	Executor        StageExecutor `json:"executor"`
	State           string        `json:"state"`
	StartedAt       *time.Time    `json:"started_at"`
	EndedAt         *time.Time    `json:"ended_at"`
	FailureCategory *string       `json:"failure_category"`
	FailureReason   *string       `json:"failure_reason"`
	CreatedAt       time.Time     `json:"created_at"`
	UpdatedAt       time.Time     `json:"updated_at"`
}

// StageExecutor mirrors the OpenAPI executor sub-schema.
type StageExecutor struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// ListStagesResult is the response envelope for GET /v0/runs/{id}/stages.
type ListStagesResult struct {
	Items []Stage `json:"items"`
}

// ListRunStages calls GET /v0/runs/{run_id}/stages. Stages come back
// ordered by sequence ascending.
func (c *Client) ListRunStages(ctx context.Context, runID uuid.UUID) (*ListStagesResult, error) {
	var res ListStagesResult
	if err := c.do(ctx, http.MethodGet, "/v0/runs/"+runID.String()+"/stages", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// RunStageWait is the CLI-side projection of the GET
// /v0/runs/{run_id}/stages/{stage_id} response's wait envelope (#1252).
// Only the fields the `run watch` watcher needs are projected. It
// deliberately does NOT embed Stage: the backend response embeds the
// canonical stage shape (which carries its own `state` json tag) AND
// adds a top-level `state`/`terminal` envelope; embedding Stage would
// shadow-collide on the `state` key and hide the top-level `terminal`
// flag. A purpose-built struct keeps both unambiguous.
type RunStageWait struct {
	ID              uuid.UUID `json:"id"`
	RunID           uuid.UUID `json:"run_id"`
	State           string    `json:"state"`
	Terminal        bool      `json:"terminal"`
	FailureCategory *string   `json:"failure_category"`
	FailureReason   *string   `json:"failure_reason"`
}

// GetRunStageWait calls GET /v0/runs/{run_id}/stages/{stage_id},
// decoding the top-level {state, terminal, failure_*} wait envelope
// (#1252). waitSeconds>0 adds the opt-in bounded server-side long-poll
// (?wait=<n>) so the call returns the moment the stage settles (terminal
// OR parked); <=0 omits the query for an immediate single read. The
// backend clamps ?wait above its own cap, so any positive value is safe.
func (c *Client) GetRunStageWait(ctx context.Context, runID, stageID uuid.UUID, waitSeconds int) (*RunStageWait, error) {
	path := "/v0/runs/" + runID.String() + "/stages/" + stageID.String()
	if waitSeconds > 0 {
		path += "?wait=" + strconv.Itoa(waitSeconds)
	}
	var res RunStageWait
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ApprovalDecision is the typed enum the approvals endpoint accepts.
type ApprovalDecision string

// Approval decisions.
const (
	ApprovalApprove ApprovalDecision = "approve"
	ApprovalReject  ApprovalDecision = "reject"
)

// SubmitApprovalInput is the request body for POST /v0/stages/{id}/approvals.
type SubmitApprovalInput struct {
	Decision ApprovalDecision `json:"decision"`
	Comment  string           `json:"comment,omitempty"`
	// PlanArtifactID names the plan that was read. Never look it up only to
	// fill it in.
	PlanArtifactID string `json:"plan_artifact_id,omitempty"`
}

// ApprovalResult is the decoded 200 body of POST /v0/stages/{id}/
// approvals (#986). On a first submission the duplicate fields are
// absent (zero values) and Stage reflects the post-transition state.
// On a duplicate — the same subject already decided this stage —
// DuplicateSubmission is true, the prior decision stands, the stage
// state is unchanged, and the backend ran no gates and emitted no
// audit entries; PriorDecision/PriorSubmittedAt carry the EXISTING
// approval row's provenance.
// omitempty so `--output json` re-encodes a first submission without
// the keys, matching the wire's additive-only contract.
type ApprovalResult struct {
	Stage
	DuplicateSubmission bool   `json:"duplicate_submission,omitempty"`
	PriorDecision       string `json:"prior_decision,omitempty"`
	PriorSubmittedAt    string `json:"prior_submitted_at,omitempty"`
}

// SubmitApproval calls POST /v0/stages/{stage_id}/approvals.
// The response is the updated Stage with state transitioned to
// succeeded (approve) or failed (reject), plus the #986 duplicate
// labeling when the submission was a no-op re-submission.
func (c *Client) SubmitApproval(ctx context.Context, stageID uuid.UUID, in SubmitApprovalInput) (*ApprovalResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res ApprovalResult
	if err := c.do(ctx, http.MethodPost, "/v0/stages/"+stageID.String()+"/approvals", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SubmitReviseInput is the request body for POST /v0/stages/{id}/revise
// (#1099). Constraint is the operator's binding design constraint the
// planner must revise the prior plan to satisfy — REQUIRED.
// ForceAdditionalPass is the bounded operator override (grant ONE revise
// pass beyond the normal budget, hard-capped at 3 total passes).
type SubmitReviseInput struct {
	Constraint          string `json:"constraint"`
	ForceAdditionalPass bool   `json:"force_additional_pass,omitempty"`
}

// SubmitRevise calls POST /v0/stages/{stage_id}/revise (#1099) — the
// plan-gate revise verdict. It re-opens the plan stage parked at
// awaiting_approval, re-planning in place against the operator's binding
// constraint (injected into the re-dispatched plan prompt with the prior
// plan as the revision base), and returns the re-opened Stage (pending,
// or dispatched once the orchestrator advances it).
//
// Since #3442 the 200 body also carries an optional `revision_base` object —
// the server's measurement of the prior plan against the revision-base cap —
// so the result is a ReviseResult (the Stage plus that field). Absent on an
// older backend or when no prior plan artifact was loadable.
func (c *Client) SubmitRevise(ctx context.Context, stageID uuid.UUID, in SubmitReviseInput) (*ReviseResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res ReviseResult
	if err := c.do(ctx, http.MethodPost, "/v0/stages/"+stageID.String()+"/revise", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ReviseResult mirrors the backend's revise 200 body
// (`backend/internal/server/revise.go::reviseResponse`): the re-opened Stage
// with the optional `revision_base` measurement (#3442). A convention mirror
// like Stage — the CLI is a separate module.
type ReviseResult struct {
	Stage
	RevisionBase *RevisionBaseAssessment `json:"revision_base,omitempty"`
}

// Revision-base render modes reported by RevisionBaseAssessment.Mode. Mirror
// of the backend's prompt.RevisionBaseMode* constants.
const (
	RevisionBaseModeWhole        = "whole"
	RevisionBaseModeDigest       = "digest"
	RevisionBaseModeDigestShrunk = "digest_shrunk"
	RevisionBaseModeCut          = "cut"
)

// RevisionBaseAssessment mirrors the backend's
// `backend/internal/prompt.RevisionBaseAssessment` byte-for-byte on the wire
// (#3442): how the prior plan — the revision base the re-plan agent
// receives — was rendered against the revision-base cap. Elided=false with
// Mode "whole" means the re-plan prompt carries the whole prior plan;
// Elided=true means it does not, and Mode says what it carries instead: a
// step-complete digest ("digest" / "digest_shrunk") or, for a prior artifact
// that did not decode as a plan carrying approach steps, a byte-cut prefix
// ("cut").
type RevisionBaseAssessment struct {
	OriginalBytes   int                   `json:"original_bytes"`
	CapBytes        int                   `json:"cap_bytes"`
	Elided          bool                  `json:"elided"`
	Mode            string                `json:"mode"`
	RenderedBytes   int                   `json:"rendered_bytes"`
	ElidedBytes     int                   `json:"elided_bytes"`
	Elisions        []RevisionBaseElision `json:"elisions,omitempty"`
	ElisionsOmitted int                   `json:"elisions_omitted,omitempty"`
	UnrenderedKeys  []string              `json:"unrendered_keys,omitempty"`
}

// RevisionBaseElision mirrors the backend's prompt.RevisionBaseElision: one
// named per-body cut the digest performed.
type RevisionBaseElision struct {
	Field        string `json:"field"`
	BytesShown   int    `json:"bytes_shown"`
	BytesDropped int    `json:"bytes_dropped"`
}

// RevisionBaseNotice is the one operator-facing sentence for an elided
// revision base, selected BY MODE (#3442): it claims a step-complete digest
// only when the mode is a digest, and says byte-cut prefix for the cut
// fallback — mirroring the backend's prompt.RevisionBaseElisionSummary.
// Empty when the assessment is nil or not elided.
func RevisionBaseNotice(a *RevisionBaseAssessment) string {
	if a == nil || !a.Elided {
		return ""
	}
	switch a.Mode {
	case RevisionBaseModeDigest:
		return fmt.Sprintf("the prior plan is %d bytes, over the %d-byte revision-base cap; the re-plan agent receives a step-complete digest (%d rendered / %d elided bytes), not the whole plan",
			a.OriginalBytes, a.CapBytes, a.RenderedBytes, a.ElidedBytes)
	case RevisionBaseModeDigestShrunk:
		return fmt.Sprintf("the prior plan is %d bytes, over the %d-byte revision-base cap; the re-plan agent receives a SHRUNKEN step-complete digest with step and criterion bodies withheld (%d rendered / %d elided bytes), not the whole plan",
			a.OriginalBytes, a.CapBytes, a.RenderedBytes, a.ElidedBytes)
	default:
		return fmt.Sprintf("the prior plan is %d bytes, over the %d-byte revision-base cap, and did not decode as a plan carrying approach steps; the re-plan agent receives a byte-cut prefix (%d shown / %d dropped bytes) with an elision marker, NOT a digest",
			a.OriginalBytes, a.CapBytes, a.RenderedBytes, a.ElidedBytes)
	}
}

// AuditEntry is the CLI-side projection of the OpenAPI AuditEntry
// schema. Payload is left as raw JSON so the CLI can render or pass
// through whatever shape a given category emits — categories grow
// over time and the CLI shouldn't need to track each one.
type AuditEntry struct {
	ID           uuid.UUID       `json:"id"`
	Sequence     int64           `json:"sequence"`
	RunID        uuid.UUID       `json:"run_id"`
	StageID      *uuid.UUID      `json:"stage_id"`
	Timestamp    time.Time       `json:"ts"`
	Category     string          `json:"category"`
	ActorKind    *string         `json:"actor_kind"`
	ActorSubject *string         `json:"actor_subject"`
	Payload      json.RawMessage `json:"payload"`
	PrevHash     *string         `json:"prev_hash"`
	EntryHash    string          `json:"entry_hash"`
}

// ListRunAuditFilter scopes a ListRunAudit call. Empty values are
// dropped from the query string; zero Limit lets the server pick its
// default (50, per the OpenAPI default; 500 max).
type ListRunAuditFilter struct {
	Category string
	StageID  string
	Limit    int
	Cursor   string
}

// ListRunAuditResult is the paginated response envelope.
type ListRunAuditResult struct {
	Items      []AuditEntry `json:"items"`
	NextCursor string       `json:"next_cursor"`
}

// ListRunAudit calls GET /v0/runs/{run_id}/audit with optional
// category / stage / pagination filters. Entries come back
// sequence-ascending; the cursor stays opaque to the CLI — the
// server defines its encoding.
func (c *Client) ListRunAudit(ctx context.Context, runID uuid.UUID, f ListRunAuditFilter) (*ListRunAuditResult, error) {
	q := url.Values{}
	if f.Category != "" {
		q.Set("category", f.Category)
	}
	if f.StageID != "" {
		q.Set("stage_id", f.StageID)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	path := "/v0/runs/" + runID.String() + "/audit"
	if encoded := q.Encode(); encoded != "" {
		path = path + "?" + encoded
	}
	var res ListRunAuditResult
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ExportAuditParams scopes an audit export request (GET
// /v0/audit/export and GET /v0/audit/export.csv). Empty scalar values
// are dropped from the query string; the CLI passes the filter shape
// through unchanged so the server-authoritative run_id-vs-repo/date
// mutual exclusion (ADR-054) is enforced in one place. RunIDs is the
// repeatable run_id parameter. Cursor drives the header-based
// continuation; the export methods take one page per call and the
// caller follows X-Fishhawk-Export-Next-Cursor.
type ExportAuditParams struct {
	From   string
	To     string
	Repo   string
	RunIDs []string
	Limit  int
	Cursor string
}

// ExportPage is one page of an audit export: the raw response body
// (bytes preserved verbatim — the JSON body must byte-parse through the
// verifier's DisallowUnknownFields ParseExport, and the CSV body is
// concatenated as-is) plus the parsed continuation pair. Complete is
// the X-Fishhawk-Export-Complete header; NextCursor is
// X-Fishhawk-Export-Next-Cursor (empty when Complete is true).
type ExportPage struct {
	Body       []byte
	Complete   bool
	NextCursor string
}

// ExportAudit calls GET /v0/audit/export for one page. It returns the
// raw JSON body and the continuation headers; the caller follows
// NextCursor until Complete. Non-2xx surfaces the *APIError envelope.
func (c *Client) ExportAudit(ctx context.Context, p ExportAuditParams) (*ExportPage, error) {
	return c.exportRaw(ctx, "/v0/audit/export", p)
}

// ExportAuditCSV calls GET /v0/audit/export.csv for one page. Same
// continuation semantics as ExportAudit; the body is CSV text.
func (c *Client) ExportAuditCSV(ctx context.Context, p ExportAuditParams) (*ExportPage, error) {
	return c.exportRaw(ctx, "/v0/audit/export.csv", p)
}

// exportRaw builds the shared export query, performs the request, and
// returns the raw body plus the continuation headers. Unlike do it does
// not JSON-decode the body (JSON export bytes must stay verbatim for the
// verifier; CSV is not JSON at all) and it reads the two continuation
// headers, which do exposes to no caller.
func (c *Client) exportRaw(ctx context.Context, basePath string, p ExportAuditParams) (*ExportPage, error) {
	if c.BaseURL == "" {
		return nil, errors.New("httpclient: BaseURL not set")
	}
	q := url.Values{}
	if p.From != "" {
		q.Set("from", p.From)
	}
	if p.To != "" {
		q.Set("to", p.To)
	}
	if p.Repo != "" {
		q.Set("repo", p.Repo)
	}
	for _, id := range p.RunIDs {
		q.Add("run_id", id)
	}
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
	}
	path := basePath
	if encoded := q.Encode(); encoded != "" {
		path = path + "?" + encoded
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		var env errorEnvelope
		if json.Unmarshal(raw, &env) == nil {
			apiErr.Code = env.Error.Code
			apiErr.Message = env.Error.Message
			apiErr.Details = env.Error.Details
			apiErr.ErrorRef = env.Error.ErrorRef
		}
		return nil, apiErr
	}

	// The continuation markers ride response headers because the JSON
	// body is the strict three-field Export v1 shape (ParseExport
	// DisallowUnknownFields). A missing/unparseable Complete header
	// decodes as false; the caller's no-cursor guard then fails loud
	// rather than looping.
	complete, _ := strconv.ParseBool(resp.Header.Get("X-Fishhawk-Export-Complete"))
	return &ExportPage{
		Body:       raw,
		Complete:   complete,
		NextCursor: resp.Header.Get("X-Fishhawk-Export-Next-Cursor"),
	}, nil
}

// RetryStage calls POST /v0/stages/{stage_id}/retry for a retryable failed
// stage or an eligible succeeded acceptance stage. It returns the updated
// stage or an *APIError carrying the server's refusal code.
func (c *Client) RetryStage(ctx context.Context, stageID uuid.UUID) (*Stage, error) {
	var stage Stage
	if err := c.do(ctx, http.MethodPost, "/v0/stages/"+stageID.String()+"/retry", nil, &stage); err != nil {
		return nil, err
	}
	return &stage, nil
}

// ShipLocalPullRequestInput is the request body for POST /v0/runs/{run_id}/pull-request.
// Field names match the backend's pullRequestBody wire shape. BaseSHA is omitempty
// per the spec but the backend validates it as non-empty at runtime; callers must supply it.
type ShipLocalPullRequestInput struct {
	PRNumber          int    `json:"pr_number"`
	PRURL             string `json:"pr_url"`
	Branch            string `json:"branch"`
	HeadSHA           string `json:"head_sha"`
	BaseSHA           string `json:"base_sha,omitempty"`
	Title             string `json:"title"`
	Body              string `json:"body"`
	FilesChangedCount int    `json:"files_changed_count,omitempty"`
}

// ShipLocalPullRequestResult mirrors the backend's pullRequestResponse.
type ShipLocalPullRequestResult struct {
	ID          uuid.UUID `json:"id"`
	StageID     uuid.UUID `json:"stage_id"`
	ContentHash string    `json:"content_hash"`
	PRNumber    int       `json:"pr_number"`
	PRURL       string    `json:"pr_url"`
	HeadSHA     string    `json:"head_sha"`
	Idempotent  bool      `json:"idempotent"`
}

// ShipLocalPullRequest calls POST /v0/runs/{run_id}/pull-request?stage_id={stage_id}.
// Auth is bearer-token only; no X-Fishhawk-Signature is sent.
func (c *Client) ShipLocalPullRequest(ctx context.Context, runID, stageID uuid.UUID, in ShipLocalPullRequestInput) (*ShipLocalPullRequestResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	path := "/v0/runs/" + runID.String() + "/pull-request?stage_id=" + stageID.String()
	var res ShipLocalPullRequestResult
	if err := c.do(ctx, http.MethodPost, path, body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScopeAmendmentPath is one path entry of a scope amendment: the
// repo-relative path plus its operation (create | modify | delete).
// Mirrors the backend scopeamendment.PathEntry wire shape.
type ScopeAmendmentPath struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
}

// ScopeAmendment is the CLI-side projection of the backend
// scopeAmendmentResponse wire shape (one mid-stage scope-amendment
// request). Field names + types match the wire shape verbatim. Only
// the fields watch.go's pending-amendment poll reads are projected;
// the #983 headroom fields are intentionally omitted (additive,
// ignored on decode).
type ScopeAmendment struct {
	ID             uuid.UUID            `json:"id"`
	RunID          uuid.UUID            `json:"run_id"`
	StageID        uuid.UUID            `json:"stage_id"`
	Paths          []ScopeAmendmentPath `json:"paths"`
	Reason         string               `json:"reason"`
	Status         string               `json:"status"`
	DecisionReason *string              `json:"decision_reason,omitempty"`
	DecidedBy      *string              `json:"decided_by,omitempty"`
	RequestedAt    time.Time            `json:"requested_at"`
	DecidedAt      *time.Time           `json:"decided_at,omitempty"`
}

// scopeAmendmentListResult is the GET list envelope.
type scopeAmendmentListResult struct {
	Items []ScopeAmendment `json:"items"`
}

// ListScopeAmendments calls GET /v0/runs/{run_id}/scope-amendments,
// decoding the {items:[...]} envelope. waitSeconds>0 adds the opt-in
// bounded server-side long-poll (?wait=<n>, #1035) so a newly-decided
// amendment surfaces promptly; <=0 omits the query for the unchanged
// single-list behavior. The backend clamps ?wait above its own cap,
// so any positive value is safe.
func (c *Client) ListScopeAmendments(ctx context.Context, runID uuid.UUID, waitSeconds int) ([]ScopeAmendment, error) {
	path := "/v0/runs/" + runID.String() + "/scope-amendments"
	if waitSeconds > 0 {
		path += "?wait=" + strconv.Itoa(waitSeconds)
	}
	var res scopeAmendmentListResult
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

// Artifact is the CLI-side projection of the OpenAPI Artifact schema.
// Content is left as raw JSON so the caller decodes only the shape it
// needs (deploy.go decodes the "deployment"-kind artifact's content
// into Deployment).
type Artifact struct {
	ID            uuid.UUID       `json:"id"`
	StageID       uuid.UUID       `json:"stage_id"`
	Kind          string          `json:"kind"`
	SchemaVersion *string         `json:"schema_version"`
	ContentHash   string          `json:"content_hash"`
	Content       json.RawMessage `json:"content,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
}

// listArtifactsResult is the GET artifacts list envelope.
type listArtifactsResult struct {
	Items []Artifact `json:"items"`
}

// ListStageArtifacts calls GET /v0/stages/{stage_id}/artifacts.
// Artifacts come back ordered by created_at ascending.
func (c *Client) ListStageArtifacts(ctx context.Context, stageID uuid.UUID) ([]Artifact, error) {
	var res listArtifactsResult
	if err := c.do(ctx, http.MethodGet, "/v0/stages/"+stageID.String()+"/artifacts", nil, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

// RollbackDeploymentResult is the decoded 202 body of POST
// /v0/runs/{run_id}/deployment/rollback. Field names + types match the
// backend rollbackResponse wire shape (backend/internal/server/deploy_rollback.go)
// verbatim: the run + deploy stage the rollback targets, the resolved external
// rollback handle (GHARunID/ExternalRunURL, omitempty when the dispatch endpoint
// returns no run id yet, e.g. a github_actions dispatch whose run isn't visible),
// and the human Message explaining when the rolled_back outcome is recorded.
type RollbackDeploymentResult struct {
	RunID          uuid.UUID `json:"run_id"`
	StageID        uuid.UUID `json:"stage_id"`
	Target         string    `json:"target"`
	GHARunID       int64     `json:"gha_run_id,omitempty"`
	ExternalRunURL string    `json:"external_run_url,omitempty"`
	Message        string    `json:"message"`
}

// RollbackDeployment calls POST /v0/runs/{run_id}/deployment/rollback (no
// request body) — the operator-triggered rollback sub-action for a delegating
// deploy (ADR-038 / #1386). The endpoint re-dispatches the same external
// pipeline down its rollback path and returns the rollback run handle (202).
// Server-side preconditions surface as *APIError verbatim: a deploy stage that
// has not settled (409 deploy_not_settled), a run whose cached spec carries no
// delegating deploy stage (422 rollback_unconfigured), or a token missing the
// write:deploy scope (403 insufficient_scope).
func (c *Client) RollbackDeployment(ctx context.Context, runID uuid.UUID) (*RollbackDeploymentResult, error) {
	var res RollbackDeploymentResult
	if err := c.do(ctx, http.MethodPost, "/v0/runs/"+runID.String()+"/deployment/rollback", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- releases (E33.5 / #1590, ADR-051) ---

// ReleaseNotesResult is the decoded 201 body of POST /v0/releases/notes: the
// persisted release_notes artifact's id + coordinates + content hash + rendered
// markdown. Field names + types match the backend releaseNotesPersistResponse
// wire shape verbatim. The same shape backs `release prepare` output.
type ReleaseNotesResult struct {
	ArtifactID  string `json:"artifact_id"`
	StageID     string `json:"stage_id"`
	Repo        string `json:"repo"`
	From        string `json:"from"`
	To          string `json:"to"`
	ContentHash string `json:"content_hash"`
	Markdown    string `json:"markdown"`
}

// PrepareReleaseNotesInput is the request body for POST /v0/releases/notes. The
// backend decodes it with DisallowUnknownFields, so the field set is exact.
type PrepareReleaseNotesInput struct {
	Repo    string `json:"repo"`
	From    string `json:"from"`
	To      string `json:"to"`
	StageID string `json:"stage_id"`
}

// PreviewReleaseNotes calls GET /v0/releases/notes/preview?repo=&from=&to=.
// Unlike every other endpoint this one returns text/markdown, not JSON, so it
// reads the raw response body verbatim rather than JSON-decoding it. Non-2xx
// still carries the JSON error envelope and surfaces as *APIError.
func (c *Client) PreviewReleaseNotes(ctx context.Context, repo, from, to string) (string, error) {
	if c.BaseURL == "" {
		return "", errors.New("httpclient: BaseURL not set")
	}
	q := url.Values{}
	q.Set("repo", repo)
	q.Set("from", from)
	q.Set("to", to)
	path := "/v0/releases/notes/preview?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "text/markdown")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		var env errorEnvelope
		if json.Unmarshal(raw, &env) == nil {
			apiErr.Code = env.Error.Code
			apiErr.Message = env.Error.Message
			apiErr.Details = env.Error.Details
			apiErr.ErrorRef = env.Error.ErrorRef
		}
		return "", apiErr
	}
	return string(raw), nil
}

// PrepareReleaseNotes calls POST /v0/releases/notes — it assembles + renders the
// release notes for the ref range and persists them as a release_notes artifact
// keyed to StageID, returning the artifact id + content hash + markdown. Server
// rejections (validation_failed 400, insufficient_scope 403, stage_not_found
// 404, release_notes_unconfigured 503, …) surface as *APIError verbatim.
func (c *Client) PrepareReleaseNotes(ctx context.Context, in PrepareReleaseNotesInput) (*ReleaseNotesResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res ReleaseNotesResult
	if err := c.do(ctx, http.MethodPost, "/v0/releases/notes", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CutReleaseInput is the request body for POST /v0/releases/cut. StageID and
// BumpLevel are optional (omitempty), matching the backend's optional fields;
// the backend decodes with DisallowUnknownFields, so the field set is exact.
type CutReleaseInput struct {
	Repo       string `json:"repo"`
	RunID      string `json:"run_id"`
	StageID    string `json:"stage_id,omitempty"`
	ArtifactID string `json:"artifact_id"`
	Version    string `json:"version"`
	BumpLevel  string `json:"bump_level,omitempty"`
}

// CutReleaseResult is the decoded 201 body of POST /v0/releases/cut: the
// ratified version + source artifact + content hash + recorded advisory bump
// level, plus a recorded flag affirming the release_cut audit entry landed. The
// endpoint records the DECISION only — no git tag is pushed (the tag push stays
// a human git action per the delegating posture).
type CutReleaseResult struct {
	Version     string `json:"version"`
	ArtifactID  string `json:"artifact_id"`
	ContentHash string `json:"content_hash"`
	BumpLevel   string `json:"bump_level,omitempty"`
	Recorded    bool   `json:"recorded"`
}

// CutRelease calls POST /v0/releases/cut — it records the operator's ratified
// release-version decision as a release_cut audit entry on the release run's
// chain after validating that ArtifactID names a real release_notes artifact.
// Server rejections (validation_failed 400, insufficient_scope 403,
// artifact_not_found 404, artifact_wrong_kind 409, release_cut_unconfigured
// 503, …) surface as *APIError verbatim.
func (c *Client) CutRelease(ctx context.Context, in CutReleaseInput) (*CutReleaseResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res CutReleaseResult
	if err := c.do(ctx, http.MethodPost, "/v0/releases/cut", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// PublishReleaseInput is the request body for POST /v0/releases/publish. StageID
// is optional (omitempty); the backend decodes with DisallowUnknownFields, so
// the field set is exact.
type PublishReleaseInput struct {
	Repo       string `json:"repo"`
	Tag        string `json:"tag"`
	RunID      string `json:"run_id"`
	StageID    string `json:"stage_id,omitempty"`
	ArtifactID string `json:"artifact_id"`
}

// PublishReleaseResult is the decoded 200 body of POST /v0/releases/publish: the
// release URL + tag + source artifact + content hash, plus published/idempotent
// flags distinguishing a real publish from a no-op re-invoke. Asset reports
// whether the fixed-name asset is managed on this Release; AssetSkippedReason
// names why when it is not (release_immutable).
type PublishReleaseResult struct {
	ReleaseURL         string `json:"release_url"`
	Tag                string `json:"tag"`
	ArtifactID         string `json:"artifact_id"`
	ContentHash        string `json:"content_hash"`
	Published          bool   `json:"published"`
	Idempotent         bool   `json:"idempotent"`
	Asset              bool   `json:"asset"`
	AssetSkippedReason string `json:"asset_skipped_reason,omitempty"`
}

// PublishRelease calls POST /v0/releases/publish — it sets the GitHub Release
// body to the persisted release_notes markdown, attaches the fixed-name asset
// on a mutable Release (an immutable one gets the body only), and records a
// release_published audit entry. Idempotent on content hash. Server rejections
// (validation_failed 400, insufficient_scope 403, artifact_not_found 404,
// release_not_found 404, artifact_wrong_kind 409, github_app_not_installed 503,
// …) surface as *APIError verbatim.
func (c *Client) PublishRelease(ctx context.Context, in PublishReleaseInput) (*PublishReleaseResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res PublishReleaseResult
	if err := c.do(ctx, http.MethodPost, "/v0/releases/publish", body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// Campaign is the CLI-side projection of the OpenAPI Campaign schema
// (ADR-047 / #1437): the parent record of an epic-driven multi-issue
// run. Field names + types match the wire shape verbatim.
type Campaign struct {
	ID          uuid.UUID `json:"id"`
	Repo        string    `json:"repo"`
	EpicRef     string    `json:"epic_ref"`
	State       string    `json:"state"`
	PausePolicy string    `json:"pause_policy"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CampaignPauseReason explains why a paused item was handed off to a
// human by the auto-driver (E25.7). Present only while an item is — or
// was — paused. Mirrors the OpenAPI CampaignItem.pause_reason sub-shape.
type CampaignPauseReason struct {
	PageEvent string     `json:"page_event,omitempty"`
	RunID     *uuid.UUID `json:"run_id,omitempty"`
	StageID   *uuid.UUID `json:"stage_id,omitempty"`
	Gate      string     `json:"gate,omitempty"`
}

// CampaignItem is the CLI-side projection of the OpenAPI CampaignItem
// schema: one issue within a campaign. RunID is nil until a run is
// assigned; PauseReason is nil unless the item is/was paused (E25.7).
type CampaignItem struct {
	ID          uuid.UUID            `json:"id"`
	IssueRef    string               `json:"issue_ref"`
	DependsOn   []string             `json:"depends_on"`
	RunID       *uuid.UUID           `json:"run_id,omitempty"`
	State       string               `json:"state"`
	PauseReason *CampaignPauseReason `json:"pause_reason,omitempty"`
	CreatedAt   time.Time            `json:"created_at"`
	UpdatedAt   time.Time            `json:"updated_at"`
}

// CampaignRollup is the engine's readiness partition over a campaign's
// items. Every slice holds issue refs; an item appears in exactly one
// slice. Each field is always an array (never null) on the wire.
type CampaignRollup struct {
	Eligible  []string `json:"eligible"`
	Blocked   []string `json:"blocked"`
	Running   []string `json:"running"`
	Done      []string `json:"done"`
	Failed    []string `json:"failed"`
	Cancelled []string `json:"cancelled"`
	Paused    []string `json:"paused"`
}

// CampaignNextAction is the single next step for the operator-agent,
// distilled from the rollup. IssueRef + Detail are omitted for the
// wait/complete actions per the OpenAPI shape.
type CampaignNextAction struct {
	Action   string `json:"action"`
	IssueRef string `json:"issue_ref,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// CampaignStatus is the campaign rollup surface: the campaign, its
// items, the engine's readiness partition, and the distilled next
// action. The surface the operator-agent polls to drive a campaign.
type CampaignStatus struct {
	Campaign   Campaign           `json:"campaign"`
	Items      []CampaignItem     `json:"items"`
	Rollup     CampaignRollup     `json:"rollup"`
	NextAction CampaignNextAction `json:"next_action"`
}

// CreateCampaignInput is what CreateCampaign marshals into the POST
// /v0/campaigns body. PausePolicy is optional — empty omits the field
// so the backend applies its `pause_campaign` default.
//
// OperatorAgent is the OPTIONAL campaign-level operator_agent override
// (E25.12 / #1451), mirroring the backend campaignCreateRequest and the
// MCP apiClient request struct. It is carried as raw JSON bytes: a nil
// field omits the key (each issue-run inherits its workflow default),
// while an explicit `[]byte("{}")` is a valid wholesale override that
// must reach the wire (page on every action). json.RawMessage's
// omitempty drops only a nil/zero-length value, so this preserves the
// explicit-empty-`{}` vs omitted distinction the MCP path carries after
// #1470/#1475.
type CreateCampaignInput struct {
	Repo          string          `json:"repo"`
	EpicRef       string          `json:"epic_ref"`
	PausePolicy   string          `json:"pause_policy,omitempty"`
	OperatorAgent json.RawMessage `json:"operator_agent,omitempty"`
}

// CreateCampaign calls POST /v0/campaigns. The 201 body is the created
// Campaign. Server-side rejections (validation_failed 400,
// insufficient_scope 403, repo_not_installed 422, …) surface as
// *APIError with the envelope's code.
func (c *Client) CreateCampaign(ctx context.Context, in CreateCampaignInput) (*Campaign, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var camp Campaign
	if err := c.do(ctx, http.MethodPost, "/v0/campaigns", body, &camp); err != nil {
		return nil, err
	}
	return &camp, nil
}

// GetCampaignStatus calls GET /v0/campaigns/{id}/status, decoding the
// campaign + items + rollup + next_action surface.
func (c *Client) GetCampaignStatus(ctx context.Context, id uuid.UUID) (*CampaignStatus, error) {
	var st CampaignStatus
	if err := c.do(ctx, http.MethodGet, "/v0/campaigns/"+id.String()+"/status", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// ListCampaignsFilter scopes a ListCampaigns call. Empty values are
// dropped from the query string; the repo and state filters AND
// together server-side.
type ListCampaignsFilter struct {
	Repo   string
	State  string
	Limit  int
	Cursor string
}

// ListCampaignsResult is the paginated response envelope (the same
// {items, next_cursor} cursor-pagination shape as ListRuns).
type ListCampaignsResult struct {
	Items      []Campaign `json:"items"`
	NextCursor string     `json:"next_cursor"`
}

// ListCampaigns calls GET /v0/campaigns with optional filters and
// cursor. Campaigns come back ordered by created_at descending.
func (c *Client) ListCampaigns(ctx context.Context, f ListCampaignsFilter) (*ListCampaignsResult, error) {
	q := url.Values{}
	if f.Repo != "" {
		q.Set("repo", f.Repo)
	}
	if f.State != "" {
		q.Set("state", f.State)
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	path := "/v0/campaigns"
	if encoded := q.Encode(); encoded != "" {
		path = path + "?" + encoded
	}
	var res ListCampaignsResult
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ResumeCampaign calls POST /v0/campaigns/{id}/resume (no request
// body) — the operator's hand-back after the auto-driver paged a human
// at a run gate (E25.7). The 200 body is the resumed Campaign (now
// running). "Nothing to resume" surfaces as *APIError (409
// campaign_not_paused); a token missing write:campaigns surfaces as 403
// insufficient_scope.
func (c *Client) ResumeCampaign(ctx context.Context, id uuid.UUID) (*Campaign, error) {
	var camp Campaign
	if err := c.do(ctx, http.MethodPost, "/v0/campaigns/"+id.String()+"/resume", nil, &camp); err != nil {
		return nil, err
	}
	return &camp, nil
}

// do performs the request and decodes the JSON body into out (or
// reads the error envelope on non-2xx and returns *APIError).
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	return c.doWithOptions(ctx, method, path, body, out, requestOptions{})
}

type requestOptions struct {
	refuseRedirect bool
	confirmed      bool
}

func (c *Client) doWithOptions(ctx context.Context, method, path string, body []byte, out any, opts requestOptions) error {
	if c.BaseURL == "" {
		return errors.New("httpclient: BaseURL not set")
	}

	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	if opts.confirmed {
		req.Header.Set("X-Fishhawk-Confirmation", "cli_terminal_prompt")
	}

	client := c.HTTP
	if opts.refuseRedirect {
		// Keep the caller's transport and timeout. Even a redirect to a GET
		// could turn a sent reply into a misleading success receipt.
		local := *client
		local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &local
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if opts.refuseRedirect && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &APIError{StatusCode: resp.StatusCode}
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		// A reply's 4xx status is a definite refusal even without its body.
		if opts.refuseRedirect && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return &APIError{StatusCode: resp.StatusCode}
		}
		return fmt.Errorf("read body: %w", err)
	}

	if resp.StatusCode >= 400 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		var env errorEnvelope
		if json.Unmarshal(raw, &env) == nil {
			apiErr.Code = env.Error.Code
			apiErr.Message = env.Error.Message
			apiErr.Details = env.Error.Details
			apiErr.ErrorRef = env.Error.ErrorRef
		}
		return apiErr
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
