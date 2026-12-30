package httpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const captainRequestsPath = "/v0/captain-requests"

// ListCaptainRequestsFilter applies to one page. Keep the filters unchanged
// when passing a returned NextCursor back as Cursor.
type ListCaptainRequestsFilter struct {
	Repository string
	State      string
	Cursor     string
}

// ListCaptainRequestsResult preserves each variant until the caller has
// checked its discriminators. A malformed row must not hide later rows.
// CROSS-MODULE WIRE CONTRACT: server.captainRequestListResponse (#5939).
type ListCaptainRequestsResult struct {
	Items                        []json.RawMessage `json:"items"`
	NextCursor                   string            `json:"next_cursor,omitempty"`
	ClosedEscalationCount        int               `json:"closed_escalation_count"`
	EscalationsTruncated         bool              `json:"escalations_truncated"`
	EscalationCompletenessNotice string            `json:"escalation_completeness_notice"`
}

// EscalationReference represents a display-only row. Zero age is valid.
// CROSS-MODULE WIRE CONTRACT: server.escalationReference (#5939).
type EscalationReference struct {
	SentSequence int64            `json:"sent_sequence"`
	SenderRole   string           `json:"sender_role"`
	Anchor       EscalationAnchor `json:"anchor"`
	AgeSeconds   *int64           `json:"age_seconds"`
}

// EscalationAnchor names one run, repository or issue.
// CROSS-MODULE WIRE CONTRACT: server.escalationAnchor (#5939).
type EscalationAnchor struct {
	RunID      string `json:"run_id,omitempty"`
	Repository string `json:"repository,omitempty"`
	IssueRef   string `json:"issue_ref,omitempty"`
}

// CaptainRequestResponse carries a bearer list row, expanded read or receipt.
// An absent confirmation is distinct from an unconfirmed reply.
// CROSS-MODULE WIRE CONTRACT: server.captainRequestAgentResponse (#5939).
type CaptainRequestResponse struct {
	Request        CaptainRequestView   `json:"request"`
	OpenBlocks     *int                 `json:"open_blocks,omitempty"`
	Collapsed      bool                 `json:"collapsed,omitempty"`
	CredentialKind string               `json:"credential_kind,omitempty"`
	Confirmed      *bool                `json:"confirmed,omitempty"`
	Flags          *CaptainRequestFlags `json:"flags,omitempty"`
}

// CaptainRequestView exposes server metadata and the enveloped form.
// CROSS-MODULE WIRE CONTRACT: captainrequest.AgentView (#5939).
type CaptainRequestView struct {
	Reference  string                 `json:"reference,omitempty"`
	Repository string                 `json:"repository,omitempty"`
	ID         string                 `json:"id"`
	Kind       string                 `json:"kind"`
	State      string                 `json:"state"`
	Stale      bool                   `json:"stale,omitempty"`
	RaisedAt   time.Time              `json:"raised_at"`
	ClosedAt   *time.Time             `json:"closed_at,omitempty"`
	Rendered   CaptainRequestRendered `json:"rendered"`
}

// CaptainRequestRendered keeps the complete plain-text envelope.
// CROSS-MODULE WIRE CONTRACT: captainrequest.Rendered (#5939).
type CaptainRequestRendered struct {
	Text string `json:"text"`
}

// CaptainRequestFlags are the server's reply annotations.
// CROSS-MODULE WIRE CONTRACT: captainrequest.Flags (#5939).
type CaptainRequestFlags struct {
	AnsweredByRaiser     *bool `json:"answered_by_raiser"`
	NonSessionCredential *bool `json:"non_session_credential"`
	NotSittingCaptain    *bool `json:"not_sitting_captain"`
}

// ListCaptainRequests reads one mixed page at the server's ListPageMax.
func (c *Client) ListCaptainRequests(ctx context.Context, f ListCaptainRequestsFilter) (*ListCaptainRequestsResult, error) {
	q := url.Values{"limit": {"200"}}
	if f.Repository != "" {
		q.Set("repository", f.Repository)
	}
	if f.State != "" {
		q.Set("state", f.State)
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	var page ListCaptainRequestsResult
	if err := c.do(ctx, http.MethodGet, captainRequestsPath+"?"+q.Encode(), nil, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func captainRequestPath(repository, id, suffix string) string {
	q := url.Values{"repository": {repository}}
	return captainRequestsPath + "/" + url.PathEscape(id) + suffix + "?" + q.Encode()
}

// GetCaptainRequest reads the qualified request immediately, without waiting.
func (c *Client) GetCaptainRequest(ctx context.Context, repository, id string) (*CaptainRequestResponse, error) {
	var res CaptainRequestResponse
	if err := c.do(ctx, http.MethodGet, captainRequestPath(repository, id, ""), nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// AnswerCaptainRequestInput is the complete answer body.
type AnswerCaptainRequestInput struct {
	Choice string `json:"choice"`
	Text   string `json:"text,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// DismissCaptainRequestInput is the complete dismissal body.
type DismissCaptainRequestInput struct {
	Reason string `json:"reason"`
	Note   string `json:"note"`
}

// AnswerCaptainRequest records one answer. Set confirmed only after affirmative
// consent at a terminal prompt.
func (c *Client) AnswerCaptainRequest(ctx context.Context, repository, id string, in AnswerCaptainRequestInput, confirmed bool) (*CaptainRequestResponse, error) {
	return c.replyCaptainRequest(ctx, captainRequestPath(repository, id, "/answer"), in, confirmed)
}

// DismissCaptainRequest records one dismissal with the same consent rule.
func (c *Client) DismissCaptainRequest(ctx context.Context, repository, id string, in DismissCaptainRequestInput, confirmed bool) (*CaptainRequestResponse, error) {
	return c.replyCaptainRequest(ctx, captainRequestPath(repository, id, "/dismiss"), in, confirmed)
}

func (c *Client) replyCaptainRequest(ctx context.Context, path string, in any, confirmed bool) (*CaptainRequestResponse, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var res CaptainRequestResponse
	opts := requestOptions{refuseRedirect: true, confirmed: confirmed}
	if err := c.doWithOptions(ctx, http.MethodPost, path, body, &res, opts); err != nil {
		return nil, err
	}
	return &res, nil
}
