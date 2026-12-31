package gitlabclient

// This file extends the minimal GitLab REST v4 client with the operations
// the forge.Forge GitLab adapter (ADR-058 / E45.5, #1859) maps onto the
// forge-neutral vocabulary: branch create/read/delete, the merge-request
// lifecycle (create/read/update/list/merge + the by-commit lookup), commit
// statuses, protected-branch reads, compare/diff, single-commit reads, and
// a by-id project read. It is purely additive: every method reuses the
// existing do/errForStatus plumbing and injectable Doer untouched, and the
// package still imports no forge — the adapter slice owns all sentinel
// mapping and reads *APIError.StatusCode to distinguish (e.g.) a 404 branch
// from a real error.
//
// The types here are GitLab-shaped (a merge request is a MergeRequest, a
// pipeline status is a CommitStatus); the adapter translates them into the
// forge vocabulary. Fields are the subsets the adapter reads back, decoded
// directly onto exported structs with json tags rather than through a
// parallel private response type, since every mapping is an identity.

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Commit is the subset of a GitLab commit object the forge adapter reads:
// its SHA (id), the human-facing short id/title/message, its parent SHAs,
// and the browse URL. GitLab exposes no tree SHA on this object (commit
// authoring is POST .../repository/commits with an actions[] array), which
// is why the adapter's git-data Forge methods fail closed rather than
// synthesising one.
type Commit struct {
	ID        string   `json:"id"`
	ShortID   string   `json:"short_id"`
	Title     string   `json:"title"`
	Message   string   `json:"message"`
	ParentIDs []string `json:"parent_ids"`
	WebURL    string   `json:"web_url"`
}

// Branch is the subset of a GitLab repository branch the adapter reads: the
// name, whether it is protected, and the commit it points at (Commit.ID is
// the tip SHA GetBranchSHA maps onto).
type Branch struct {
	Name      string  `json:"name"`
	Merged    bool    `json:"merged"`
	Protected bool    `json:"protected"`
	Commit    *Commit `json:"commit"`
}

// MergeRequest is the subset of a GitLab merge request the adapter maps onto
// forge.PullRequest. State is the GitLab lifecycle word (opened|closed|
// merged|locked); the adapter derives Merged from state=="merged". SHA is
// the MR's diff-head commit; MergeCommitSHA is populated once merged.
//
// MergedAt is a POINTER, deliberately — the three-state carrier exactly as
// githubclient's merged_at decode is (E64.32 / #3136): GitLab returns
// merged_at as JSON null (or omits it) on an unmerged MR, so absent/null must
// stay distinguishable from the zero time. A nil *time.Time means UNKNOWN and
// NEVER a merge at the Unix epoch; a value-typed time.Time field would decode
// a null to the epoch and silently satisfy a merged-timestamp presence gate.
type MergeRequest struct {
	ID             int        `json:"id"`
	IID            int        `json:"iid"`
	ProjectID      int        `json:"project_id"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	State          string     `json:"state"`
	SourceBranch   string     `json:"source_branch"`
	TargetBranch   string     `json:"target_branch"`
	SHA            string     `json:"sha"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	MergedAt       *time.Time `json:"merged_at"`
	WebURL         string     `json:"web_url"`
	// MergeUser is the user who merged the MR, the user who set it to
	// auto-merge (on a still-open MR), or null; MergedBy is GitLab's
	// deprecated alias (deprecated in 14.7). Both are null on an unmerged MR
	// (https://docs.gitlab.com/api/merge_requests/#get-single-mr, #4132).
	MergeUser *MergeRequestUser `json:"merge_user"`
	MergedBy  *MergeRequestUser `json:"merged_by"`
}

// MergeRequestUser is the subset of a GitLab user object the adapter reads
// off a merge request's merge_user / merged_by fields.
type MergeRequestUser struct {
	Username string `json:"username"`
}

// CommitStatus is the subset of a GitLab commit status the adapter reads
// back after publishing one. The response field is `status` (the request
// field is `state`); Name carries the status identity the adapter set (see
// SetCommitStatus).
type CommitStatus struct {
	ID          int    `json:"id"`
	SHA         string `json:"sha"`
	Ref         string `json:"ref"`
	Status      string `json:"status"`
	Name        string `json:"name"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

// BranchAccessLevel is one push/merge access entry on a protected branch:
// the numeric role level (0 "No one", 30 "Developers + Maintainers", 40
// "Maintainers", 60 "Admins") and GitLab's description of it
// (https://docs.gitlab.com/api/protected_branches/).
type BranchAccessLevel struct {
	AccessLevel            int    `json:"access_level"`
	AccessLevelDescription string `json:"access_level_description"`
}

// ProtectedBranch is the subset of a GitLab protected-branch entry the
// adapter reads: the id and rule name (an exact branch name or a `*`
// wildcard), its push/merge access levels and whether force-push is
// allowed. GitLab protection carries NO required-status-check contexts, so
// GetBranchProtection (over GetProtectedBranch) maps a present entry to an
// empty context list and a 404 to "no classic protection" — unchanged by the
// widening; the extra fields feed ReadMergeProtection over
// ListProtectedBranches (E45.66 / #3580).
type ProtectedBranch struct {
	ID                int                 `json:"id"`
	Name              string              `json:"name"`
	PushAccessLevels  []BranchAccessLevel `json:"push_access_levels"`
	MergeAccessLevels []BranchAccessLevel `json:"merge_access_levels"`
	AllowForcePush    bool                `json:"allow_force_push"`
}

// CompareDiff is one changed file in a Comparison — GitLab's per-file diff
// entry. Diff is that file's unified-diff body (hunks only, no `diff --git`
// header); the adapter prepends the synthetic header when reconstructing a
// git-style patch.
type CompareDiff struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	NewFile     bool   `json:"new_file"`
	RenamedFile bool   `json:"renamed_file"`
	DeletedFile bool   `json:"deleted_file"`
	Collapsed   bool   `json:"collapsed"`
	TooLarge    bool   `json:"too_large"`
	Diff        string `json:"diff"`
}

// Comparison is the GitLab compare result for from..to. Commit is the head
// (target) commit of the comparison; Commits is the commit list; Diffs is
// the per-file changes. CompareTimeout signals GitLab capped the diff — the
// adapter surfaces it as ComparePatchResult.Truncated rather than an error.
type Comparison struct {
	Commit         *Commit       `json:"commit"`
	Commits        []Commit      `json:"commits"`
	Diffs          []CompareDiff `json:"diffs"`
	CompareTimeout *bool         `json:"compare_timeout"` // nil when absent or null
	CompareSameRef bool          `json:"compare_same_ref"`
	// DiffFileLimit is the local ceiling for the resolved installation.
	DiffFileLimit int `json:"-"`
}

// ProjectInfo is the subset of a GET /projects/:id response the adapter
// reads: the numeric id (echoed for a parse-back sanity check on a
// "gitlab:<id>" scope ref), the web URL, the default branch (forge
// Repository), the namespaced path, and the two merge-requirement settings
// the forge.CIRequirementReader capability maps (E45.55 / #3490). Distinct
// from the package's existing Project (id + web_url only) because the forge
// adapter also needs the default branch and path; kept additive rather than
// widening Project.
type ProjectInfo struct {
	ID                int    `json:"id"`
	WebURL            string `json:"web_url"`
	DefaultBranch     string `json:"default_branch"`
	PathWithNamespace string `json:"path_with_namespace"`
	// OnlyAllowMergeIfPipelineSucceeds is the project setting that refuses
	// a merge until the head pipeline succeeds
	// (https://docs.gitlab.com/api/projects/#get-a-single-project). It is
	// the GitLab source of forge.CIRequirement.PipelineMustSucceed.
	OnlyAllowMergeIfPipelineSucceeds bool `json:"only_allow_merge_if_pipeline_succeeds"`
	// AllowMergeOnSkippedPipeline is the companion setting that lets a
	// SKIPPED pipeline satisfy the requirement above. It is the GitLab
	// source of forge.CIRequirement.AllowSkippedPipeline.
	AllowMergeOnSkippedPipeline bool `json:"allow_merge_on_skipped_pipeline"`
	// OnlyAllowMergeIfAllDiscussionsAreResolved is the project setting that
	// refuses a merge while any MR discussion is unresolved
	// (https://docs.gitlab.com/api/projects/#get-a-single-project). Read
	// informationally by forge.MergeProtectionReader (E45.66 / #3580).
	OnlyAllowMergeIfAllDiscussionsAreResolved bool `json:"only_allow_merge_if_all_discussions_are_resolved"`
}

// CreateBranch creates branch pointing at ref (a branch name, tag, or SHA).
//
//	POST /api/v4/projects/:id/repository/branches?branch=&ref=
//
// GitLab takes both parameters as query fields; the created branch object
// (name + tip commit) is returned.
func (c *Client) CreateBranch(ctx context.Context, projectID int, branch, ref string) (*Branch, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(branch) == "" {
		return nil, fmt.Errorf("gitlabclient: branch name required")
	}
	if strings.TrimSpace(ref) == "" {
		return nil, fmt.Errorf("gitlabclient: ref required")
	}

	q := url.Values{}
	q.Set("branch", branch)
	q.Set("ref", ref)
	path := fmt.Sprintf("/api/v4/projects/%d/repository/branches?%s", projectID, q.Encode())

	resp, err := c.do(ctx, http.MethodPost, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("create branch", resp); err != nil {
		return nil, err
	}

	var out Branch
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode create branch: %w", err)
	}
	return &out, nil
}

// GetBranch reads a single branch.
//
//	GET /api/v4/projects/:id/repository/branches/:branch
//
// A missing branch is a 404 *APIError (StatusCode distinguishable by the
// caller), not a nil result — the adapter maps that to ("", false, nil) in
// GetBranchSHA. The branch name is percent-encoded into one path segment so
// a slash-bearing name (feature/x) survives.
func (c *Client) GetBranch(ctx context.Context, projectID int, branch string) (*Branch, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(branch) == "" {
		return nil, fmt.Errorf("gitlabclient: branch name required")
	}

	path := fmt.Sprintf("/api/v4/projects/%d/repository/branches/%s", projectID, url.PathEscape(branch))
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("get branch", resp); err != nil {
		return nil, err
	}

	var out Branch
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode get branch: %w", err)
	}
	return &out, nil
}

// DeleteBranch deletes a branch.
//
//	DELETE /api/v4/projects/:id/repository/branches/:branch
//
// GitLab answers 204 on success. The adapter uses delete-then-recreate to
// emulate a force-update (the Branches API has no update/force operation)
// and tolerates a 404 on the delete leg via *APIError.StatusCode.
func (c *Client) DeleteBranch(ctx context.Context, projectID int, branch string) error {
	if projectID <= 0 {
		return fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(branch) == "" {
		return fmt.Errorf("gitlabclient: branch name required")
	}

	path := fmt.Sprintf("/api/v4/projects/%d/repository/branches/%s", projectID, url.PathEscape(branch))
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return errForStatus("delete branch", resp)
}

// CreateMergeRequestParams describes a merge request to open. All four
// fields are required by construction at the callsite; Description may be
// empty.
type CreateMergeRequestParams struct {
	SourceBranch string
	TargetBranch string
	Title        string
	Description  string
}

// CreateMergeRequest opens a merge request.
//
//	POST /api/v4/projects/:id/merge_requests
//
// GitLab returns 409 when an MR already exists for the source/target pair;
// the adapter maps that to forge.ErrPullRequestExists and recovers via
// ListMergeRequests.
func (c *Client) CreateMergeRequest(ctx context.Context, projectID int, p CreateMergeRequestParams) (*MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(p.SourceBranch) == "" {
		return nil, fmt.Errorf("gitlabclient: source branch required")
	}
	if strings.TrimSpace(p.TargetBranch) == "" {
		return nil, fmt.Errorf("gitlabclient: target branch required")
	}
	if strings.TrimSpace(p.Title) == "" {
		return nil, fmt.Errorf("gitlabclient: merge request title required")
	}

	body := map[string]any{
		"source_branch": p.SourceBranch,
		"target_branch": p.TargetBranch,
		"title":         p.Title,
	}
	if p.Description != "" {
		body["description"] = p.Description
	}

	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v4/projects/%d/merge_requests", projectID), body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("create merge request", resp); err != nil {
		return nil, err
	}

	var out MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode create merge request: %w", err)
	}
	return &out, nil
}

// GetMergeRequest reads a merge request by its project-scoped iid.
//
//	GET /api/v4/projects/:id/merge_requests/:iid
func (c *Client) GetMergeRequest(ctx context.Context, projectID, iid int) (*MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if iid <= 0 {
		return nil, fmt.Errorf("gitlabclient: merge request iid required")
	}

	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v4/projects/%d/merge_requests/%d", projectID, iid), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("get merge request", resp); err != nil {
		return nil, err
	}

	var out MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode get merge request: %w", err)
	}
	return &out, nil
}

// UpdateMergeRequestParams describes a merge-request edit. A nil field is
// left unchanged; a non-nil Description sends the field (empty string
// clears it), which is how the adapter's EditPullRequest replaces the body.
// StateEvent="close" closes the MR (ClosePullRequest).
type UpdateMergeRequestParams struct {
	Title       *string
	Description *string
	StateEvent  string
}

// UpdateMergeRequest edits a merge request.
//
//	PUT /api/v4/projects/:id/merge_requests/:iid
func (c *Client) UpdateMergeRequest(ctx context.Context, projectID, iid int, p UpdateMergeRequestParams) (*MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if iid <= 0 {
		return nil, fmt.Errorf("gitlabclient: merge request iid required")
	}

	body := map[string]any{}
	if p.Title != nil {
		body["title"] = *p.Title
	}
	if p.Description != nil {
		body["description"] = *p.Description
	}
	if p.StateEvent != "" {
		body["state_event"] = p.StateEvent
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("gitlabclient: update merge request: no fields to update")
	}

	resp, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v4/projects/%d/merge_requests/%d", projectID, iid), body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("update merge request", resp); err != nil {
		return nil, err
	}

	var out MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode update merge request: %w", err)
	}
	return &out, nil
}

// ListMergeRequestsParams filters a merge-request list. Empty fields are
// omitted from the query. State is a GitLab lifecycle word (opened, closed,
// merged, locked, all).
type ListMergeRequestsParams struct {
	State        string
	SourceBranch string
	TargetBranch string
}

// ListMergeRequests lists a project's merge requests filtered by state and
// source/target branch.
//
//	GET /api/v4/projects/:id/merge_requests?state=&source_branch=&target_branch=
//
// This is the adapter's recovery read for a create-time 409
// (ListOpenPullRequestsByHead).
func (c *Client) ListMergeRequests(ctx context.Context, projectID int, p ListMergeRequestsParams) ([]MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}

	q := url.Values{}
	if p.State != "" {
		q.Set("state", p.State)
	}
	if p.SourceBranch != "" {
		q.Set("source_branch", p.SourceBranch)
	}
	if p.TargetBranch != "" {
		q.Set("target_branch", p.TargetBranch)
	}
	path := fmt.Sprintf("/api/v4/projects/%d/merge_requests", projectID)
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}

	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("list merge requests", resp); err != nil {
		return nil, err
	}

	var out []MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode list merge requests: %w", err)
	}
	return out, nil
}

// ListMergeRequestsForCommit lists the merge requests associated with a
// commit SHA.
//
//	GET /api/v4/projects/:id/repository/commits/:sha/merge_requests
//
// The adapter's ListPullRequestsForCommit maps this onto the release-
// evidence PR walk.
func (c *Client) ListMergeRequestsForCommit(ctx context.Context, projectID int, sha string) ([]MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(sha) == "" {
		return nil, fmt.Errorf("gitlabclient: commit sha required")
	}

	path := fmt.Sprintf("/api/v4/projects/%d/repository/commits/%s/merge_requests", projectID, url.PathEscape(sha))
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("list merge requests for commit", resp); err != nil {
		return nil, err
	}

	var out []MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode list merge requests for commit: %w", err)
	}
	return out, nil
}

// MergeMergeRequestParams controls a merge. Squash squashes the MR's
// commits; MergeWhenPipelineSucceeds queues the merge to run once the
// pipeline passes (the adapter's EnableAutoMerge). SquashCommitMessage is
// optional. SHA, when non-empty, PINS the merge to that source-branch head
// (ADR-093 D3, E87.5 / #4296): GitLab answers 409 when it differs from the
// source branch HEAD, so a head that moved after verification is refused
// rather than merged. Empty SHA is omitted from the request (unpinned).
//
// SquashSet makes Squash TRI-STATE (E93.2 / #4658): when SquashSet is true the
// body ALWAYS carries "squash": <Squash> — an explicit true, or an explicit
// false that overrides an MR author's squash selection (an omitted key falls
// back to it). When SquashSet is false the pre-existing behaviour holds byte
// for byte: "squash": true only when Squash is true, else the key is omitted.
// An additive flag rather than a *bool Squash so no existing caller churns.
type MergeMergeRequestParams struct {
	Squash                    bool
	SquashSet                 bool
	MergeWhenPipelineSucceeds bool
	SquashCommitMessage       string
	SHA                       string
}

// MergeMergeRequest merges a merge request.
//
//	PUT /api/v4/projects/:id/merge_requests/:iid/merge
//
// GitLab returns 405/406 when the MR is not in a mergeable state; the
// adapter maps that to forge.ErrPullRequestNotMergeable.
func (c *Client) MergeMergeRequest(ctx context.Context, projectID, iid int, p MergeMergeRequestParams) (*MergeRequest, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if iid <= 0 {
		return nil, fmt.Errorf("gitlabclient: merge request iid required")
	}

	body := map[string]any{}
	switch {
	case p.SquashSet:
		body["squash"] = p.Squash
	case p.Squash:
		body["squash"] = true
	}
	if p.MergeWhenPipelineSucceeds {
		body["merge_when_pipeline_succeeds"] = true
	}
	if p.SquashCommitMessage != "" {
		body["squash_commit_message"] = p.SquashCommitMessage
	}
	if p.SHA != "" {
		body["sha"] = p.SHA
	}

	var reqBody any
	if len(body) > 0 {
		reqBody = body
	}
	resp, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v4/projects/%d/merge_requests/%d/merge", projectID, iid), reqBody)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("merge merge request", resp); err != nil {
		return nil, err
	}

	var out MergeRequest
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode merge merge request: %w", err)
	}
	return &out, nil
}

// SetCommitStatusParams describes a commit status to publish. State is the
// GitLab pipeline-status word (pending, running, success, failed, canceled).
// Name is the status IDENTITY: it MUST be sent so the status does not
// collapse to GitLab's "default" label — see SetCommitStatus.
type SetCommitStatusParams struct {
	State       string
	Name        string
	Ref         string
	TargetURL   string
	Description string
}

// SetCommitStatus publishes a pipeline/commit status on a commit.
//
//	POST /api/v4/projects/:id/statuses/:sha
//
// The status identity is sent as the `name` parameter, which GitLab's
// commit-status create API documents as the field distinguishing this
// status from other systems'
// (https://docs.gitlab.com/ee/api/commits.html#set-the-pipeline-status-of-a-commit).
// The API also accepts the legacy `context` alias, but `name` is the
// canonical field and is what we send; without it GitLab records the status
// under its "default" label and the check identity is lost.
func (c *Client) SetCommitStatus(ctx context.Context, projectID int, sha string, p SetCommitStatusParams) (*CommitStatus, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(sha) == "" {
		return nil, fmt.Errorf("gitlabclient: commit sha required")
	}
	if strings.TrimSpace(p.State) == "" {
		return nil, fmt.Errorf("gitlabclient: commit status state required")
	}

	body := map[string]any{"state": p.State}
	if p.Name != "" {
		body["name"] = p.Name
	}
	if p.Ref != "" {
		body["ref"] = p.Ref
	}
	if p.TargetURL != "" {
		body["target_url"] = p.TargetURL
	}
	if p.Description != "" {
		body["description"] = p.Description
	}

	path := fmt.Sprintf("/api/v4/projects/%d/statuses/%s", projectID, url.PathEscape(sha))
	resp, err := c.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("set commit status", resp); err != nil {
		return nil, err
	}

	var out CommitStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode set commit status: %w", err)
	}
	return &out, nil
}

// PipelineVariable is one CI/CD variable passed to a pipeline trigger. GitLab's
// create-pipeline API takes variables as an ARRAY of {key, value} objects (not a
// flat map), so this is a slice element, keeping the on-wire order deterministic.
type PipelineVariable struct {
	Key   string
	Value string
}

// CreatePipelineParams describes a pipeline to create. Ref (a branch name or
// tag) is required by GitLab; Variables may be empty.
type CreatePipelineParams struct {
	Ref       string
	Variables []PipelineVariable
}

// Pipeline is the subset of a GitLab pipeline the forge adapter reads back after
// creating one.
type Pipeline struct {
	ID     int    `json:"id"`
	SHA    string `json:"sha"`
	Ref    string `json:"ref"`
	Status string `json:"status"`
	WebURL string `json:"web_url"`
}

// CreatePipeline creates a CI/CD pipeline for a project on a ref.
//
//	POST /api/v4/projects/:id/pipeline
//
// The body is {ref, variables:[{key,value}]}: ref is required; variables is
// GitLab's array-of-objects shape (NOT a flat map), sent only when non-empty
// (https://docs.gitlab.com/ee/api/pipelines.html#create-a-new-pipeline).
func (c *Client) CreatePipeline(ctx context.Context, projectID int, p CreatePipelineParams) (*Pipeline, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(p.Ref) == "" {
		return nil, fmt.Errorf("gitlabclient: pipeline ref required")
	}

	body := map[string]any{"ref": p.Ref}
	if len(p.Variables) > 0 {
		vars := make([]map[string]any, 0, len(p.Variables))
		for _, v := range p.Variables {
			vars = append(vars, map[string]any{"key": v.Key, "value": v.Value})
		}
		body["variables"] = vars
	}

	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v4/projects/%d/pipeline", projectID), body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("create pipeline", resp); err != nil {
		return nil, err
	}

	var out Pipeline
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode create pipeline: %w", err)
	}
	return &out, nil
}

// GetProtectedBranch reads a branch's protection entry.
//
//	GET /api/v4/projects/:id/protected_branches/:branch
//
// A 404 *APIError means the branch has no protection configured — the
// adapter treats that as "no classic protection" per ADR-017. GitLab
// protection carries no required-status-check contexts, so the adapter maps
// a present entry to an empty context list.
func (c *Client) GetProtectedBranch(ctx context.Context, projectID int, branch string) (*ProtectedBranch, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(branch) == "" {
		return nil, fmt.Errorf("gitlabclient: branch name required")
	}

	path := fmt.Sprintf("/api/v4/projects/%d/protected_branches/%s", projectID, url.PathEscape(branch))
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("get protected branch", resp); err != nil {
		return nil, err
	}

	var out ProtectedBranch
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode get protected branch: %w", err)
	}
	return &out, nil
}

// ListProtectedBranches lists EVERY protected-branch rule on a project —
// exact names and `*` wildcards alike.
//
//	GET /api/v4/projects/:id/protected_branches?per_page=100
//
// It PAGES TO EXHAUSTION, bounded by maxListPages, via the rel="next" Link
// header, exactly as ListIssueNotes does (issue_ops.go), and follows a next
// link ONLY when it
// targets the client's own configured scheme+host (sameOrigin), with the
// same boundary enforced across HTTP 3xx redirects by doNoOffOriginRedirect:
// the request carries PRIVATE-TOKEN and a forge-supplied absolute URL must
// never carry it off-instance. The adapter lists rather than reusing
// GetProtectedBranch because GET .../protected_branches/:name is an
// exact-name lookup that cannot tell whether a WILDCARD rule covers a branch
// (https://docs.gitlab.com/api/protected_branches/); matching is the
// adapter's job. GitLab documents this endpoint as needing at least the
// Maintainer role, so a credential that can read the project may still draw
// a 403 here — surfaced as *APIError for the adapter to map.
func (c *Client) ListProtectedBranches(ctx context.Context, projectID int) ([]ProtectedBranch, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}

	next := c.baseURL + fmt.Sprintf("/api/v4/projects/%d/protected_branches?per_page=100", projectID)
	var out []ProtectedBranch
	for pages := 0; next != ""; pages++ {
		if err := c.sameOrigin(next, "next-page link"); err != nil {
			return nil, err
		}
		page, link, err := c.getProtectedBranchesPage(ctx, next)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		next = nextPageURL(link)
		// Fail closed rather than truncate: a partial protected-branch rule
		// list would let forge/gitlab's protectedBranchRules find no matching
		// rule and report an AUTHORITATIVE Protected:false, which the
		// onboarding readiness rung would then render as "unprotected" — the
		// exact misreading the absence-on-unprotected guard exists to prevent.
		if next != "" && pages+1 >= maxListPages {
			return nil, fmt.Errorf("gitlabclient: list protected branches for project %d exceeded the %d-page cap after accumulating %d rules with more pages remaining; refusing to return a partial protected-branch rule set", projectID, maxListPages, len(out))
		}
	}
	return out, nil
}

// getProtectedBranchesPage fetches one page of protected-branch rules at the
// absolute URL and returns the page plus the raw Link header for the caller
// to walk.
func (c *Client) getProtectedBranchesPage(ctx context.Context, absURL string) ([]ProtectedBranch, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, absURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("gitlabclient: build request: %w", err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.doNoOffOriginRedirect(req)
	if err != nil {
		return nil, "", fmt.Errorf("gitlabclient: GET %s: %w", req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("list protected branches", resp); err != nil {
		return nil, "", err
	}

	var page []ProtectedBranch
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, "", fmt.Errorf("gitlabclient: decode list protected branches: %w", err)
	}
	return page, resp.Header.Get("Link"), nil
}

// Compare compares two refs (from..to).
//
//	GET /api/v4/projects/:id/repository/compare?from=&to=&straight=
//
// The adapter passes straight=false for merge-base (three-dot) semantics
// matching the GitHub base...head contract
// (https://docs.gitlab.com/ee/api/repositories.html#compare-branches-tags-or-commits).
func (c *Client) Compare(ctx context.Context, projectID int, from, to string, straight bool) (*Comparison, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(from) == "" {
		return nil, fmt.Errorf("gitlabclient: compare from ref required")
	}
	if strings.TrimSpace(to) == "" {
		return nil, fmt.Errorf("gitlabclient: compare to ref required")
	}

	q := url.Values{}
	q.Set("from", from)
	q.Set("to", to)
	q.Set("straight", strconv.FormatBool(straight))
	path := fmt.Sprintf("/api/v4/projects/%d/repository/compare?%s", projectID, q.Encode())

	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("compare", resp); err != nil {
		return nil, err
	}

	var out Comparison
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode compare: %w", err)
	}
	// Use the self-managed default unless this client resolved to GitLab.com.
	out.DiffFileLimit = 1000
	if strings.EqualFold(c.baseURL, "https://gitlab.com") || strings.EqualFold(c.baseURL, "https://gitlab.com:443") {
		out.DiffFileLimit = 3000
	}
	return &out, nil
}

// GetCommit reads a single commit by SHA.
//
//	GET /api/v4/projects/:id/repository/commits/:sha
//
// GitLab does not expose the commit's tree SHA on this object, so the
// adapter's git-data GetCommit Forge method returns ErrUnsupported rather
// than backing it with this read.
func (c *Client) GetCommit(ctx context.Context, projectID int, sha string) (*Commit, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}
	if strings.TrimSpace(sha) == "" {
		return nil, fmt.Errorf("gitlabclient: commit sha required")
	}

	path := fmt.Sprintf("/api/v4/projects/%d/repository/commits/%s", projectID, url.PathEscape(sha))
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("get commit", resp); err != nil {
		return nil, err
	}

	var out Commit
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode get commit: %w", err)
	}
	return &out, nil
}

// GetProjectByID reads a project by its numeric id (as opposed to GetProject,
// which resolves a namespaced path).
//
//	GET /api/v4/projects/:id
//
// The adapter uses this to parse-back a "gitlab:<id>" credential scope ref
// and to resolve the default branch for the forge Repository read.
func (c *Client) GetProjectByID(ctx context.Context, projectID int) (*ProjectInfo, error) {
	if projectID <= 0 {
		return nil, fmt.Errorf("gitlabclient: project id required")
	}

	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v4/projects/%d", projectID), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := errForStatus("get project by id", resp); err != nil {
		return nil, err
	}

	var out ProjectInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gitlabclient: decode get project by id: %w", err)
	}
	return &out, nil
}

// ProjectIdentity is the current project observation for ADR-105 backfill.
// PathWithNamespace retains the forge's case, including nested groups.
type ProjectIdentity struct {
	ID                int64     `json:"id"`
	PathWithNamespace string    `json:"path_with_namespace"`
	CreatedAt         time.Time `json:"created_at"`
}

func validProjectIdentityPath(name string) bool {
	if !strings.Contains(name, "/") {
		return false
	}
	for s := range strings.SplitSeq(name, "/") {
		if s == "" || s == "." || s == ".." || s != strings.TrimSpace(s) ||
			!utf8.ValidString(s) || strings.ContainsAny(s, `\%`) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

// do enforces scheme, origin and redirect count. Check userinfo on the
// actual request at each hop too, without changing serving clients.
type projectIdentityTransport struct{ base http.RoundTripper }

func (tr projectIdentityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.User != nil {
		return nil, errors.New("gitlabclient: forbidden identity userinfo")
	}
	return tr.base.RoundTrip(req)
}

const projectIdentityRoot = "/api/v4/projects/"

// LookupProjectIdentity resolves a namespaced path. A changed spelling
// requires a single same-origin numeric redirect and a fresh by-id read.
func (c *Client) LookupProjectIdentity(ctx context.Context, name string) (ProjectIdentity, error) {
	if !validProjectIdentityPath(name) {
		return ProjectIdentity{}, errors.New("gitlabclient: invalid project path")
	}
	return c.readProjectIdentity(ctx, name, 0)
}

// GetProjectIdentityByID requires the requested id on a direct response.
func (c *Client) GetProjectIdentityByID(ctx context.Context, id int64) (ProjectIdentity, error) {
	if id <= 0 {
		return ProjectIdentity{}, errors.New("gitlabclient: positive project id required")
	}
	return c.readProjectIdentity(ctx, strconv.FormatInt(id, 10), id)
}

func (c *Client) readProjectIdentity(ctx context.Context, key string, id int64) (ProjectIdentity, error) {
	var zero ProjectIdentity
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || strings.ContainsAny(c.baseURL, "?#%\\") ||
		(base.Path != "" && path.Clean(base.Path) != base.Path) {
		return zero, errors.New("gitlabclient: unsafe identity base")
	}
	hc, ok := c.http.(*http.Client)
	if !ok || hc == nil {
		return zero, errors.New("gitlabclient: identity reads require a redirect-guarded HTTP client")
	}
	guarded := *hc
	transport := hc.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	guarded.Transport = projectIdentityTransport{base: transport}
	pinned := *c
	pinned.http = &guarded
	resp, err := pinned.do(ctx, http.MethodGet, projectIdentityRoot+url.PathEscape(key), nil)
	if err != nil {
		return zero, err
	}
	defer func() { _ = resp.Body.Close() }()
	req := resp.Request
	if req == nil {
		return zero, errors.New("gitlabclient: missing project request")
	}
	if resp.StatusCode != http.StatusOK {
		// Only a direct path 404 can be interpreted as a name miss.
		op := "project identity by id"
		if req.Response != nil {
			op = "project move target"
		} else if id == 0 {
			op = "project identity by path"
		}
		status := &http.Response{StatusCode: resp.StatusCode, Body: http.NoBody}
		if err := errForStatus(op, status); err != nil {
			return zero, err
		}
		return zero, fmt.Errorf("gitlabclient: unexpected project status %d", resp.StatusCode)
	}
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return zero, fmt.Errorf("gitlabclient: read project identity: %w", err)
	}
	if len(data) > limit {
		return zero, errors.New("gitlabclient: project identity exceeds 8 MiB")
	}
	var out ProjectIdentity
	switch {
	case jsonv2.Unmarshal(data, &out) != nil:
		return zero, errors.New("gitlabclient: invalid project identity JSON")
	case out.ID <= 0:
		return zero, errors.New("gitlabclient: invalid project id")
	case !validProjectIdentityPath(out.PathWithNamespace):
		return zero, errors.New("gitlabclient: invalid path_with_namespace")
	case out.CreatedAt.IsZero():
		return zero, errors.New("gitlabclient: missing or zero created_at")
	}
	if req.Response != nil {
		want := c.baseURL + projectIdentityRoot + strconv.FormatInt(out.ID, 10)
		if id != 0 || req.Response.Request == nil || req.Response.Request.Response != nil || req.URL.String() != want {
			return zero, errors.New("gitlabclient: invalid project move target")
		}
		fresh, err := c.GetProjectIdentityByID(ctx, out.ID)
		if err != nil {
			return zero, fmt.Errorf("gitlabclient: confirm project move: %w", err)
		}
		if fresh.PathWithNamespace != out.PathWithNamespace || !fresh.CreatedAt.Equal(out.CreatedAt) {
			return zero, errors.New("gitlabclient: inconsistent project move")
		}
		return fresh, nil
	}
	if id != 0 && id != out.ID {
		return zero, errors.New("gitlabclient: project id mismatch")
	}
	// D2 stores lowercase keys. Unicode simple folding can merge distinct keys.
	fold := strings.ToLower(key)
	if id == 0 && fold != strings.ToLower(out.PathWithNamespace) {
		return zero, errors.New("gitlabclient: project path mismatch")
	}
	return out, nil
}
