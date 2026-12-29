package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// PublishPullRequestInput is the fishhawk_publish_pull_request input (ADR-180,
// #5444). It mirrors POST /v0/runs/{run_id}/publish-pull-request.
type PublishPullRequestInput struct {
	RunID             string   `json:"run_id" jsonschema:"the human-led run that will carry the pull request"`
	Branch            string   `json:"branch" jsonschema:"the existing branch in the run's own repository; push it first"`
	BaseRef           string   `json:"base_ref" jsonschema:"the repository's default branch, for example main; another base is refused for now"`
	HeadSHA           string   `json:"head_sha" jsonschema:"the FULL commit id the branch points at"`
	Commits           []string `json:"commits" jsonschema:"the FULL id of every commit between base_ref and head_sha, head included (git rev-list base..head); each one is declared as the caller's own change"`
	Reason            string   `json:"reason" jsonschema:"why these commits are the caller's own change; recorded on the audit entries"`
	Title             string   `json:"title" jsonschema:"the pull request title, one line"`
	Body              string   `json:"body,omitempty" jsonschema:"the pull request text; Fishhawk adds a short note naming the publisher and the run"`
	VerificationClaim string   `json:"verification_claim,omitempty" jsonschema:"what the caller checked, recorded as their claim only; it is never read as a verification"`
}

// PublishPullRequestResult mirrors the backend's response body
// (server/operator_publication.go publishPullRequestResponse).
type PublishPullRequestResult struct {
	RunID               string   `json:"run_id"`
	PublicationSequence int64    `json:"publication_sequence"`
	PRNumber            int      `json:"pr_number"`
	PRURL               string   `json:"pr_url"`
	Branch              string   `json:"branch"`
	BaseRef             string   `json:"base_ref"`
	HeadSHA             string   `json:"head_sha"`
	Created             bool     `json:"created"`
	VouchedCommits      []string `json:"vouched_commits"`
	UnattributedCommits []string `json:"unattributed_commits"`
}

// PublishPullRequestOutput carries the result and the constant next step.
type PublishPullRequestOutput struct {
	Result   PublishPullRequestResult `json:"result"`
	NextStep string                   `json:"next_step"`
}

const publishPullRequestNextStep = "Nothing is approved or merged. Wait for the required checks at head_sha, have a listed member approve the pull request on GitHub, then call fishhawk_merge_run. After any new commit, call this tool again with the new head and its full commit list, and get a new approval."

// registerPublishPullRequest wires fishhawk_publish_pull_request (ADR-180).
func registerPublishPullRequest(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_publish_pull_request",
		Description: strings.TrimSpace(`
Publish a person's own branch as the pull request of a human-led run, opened by
the Fishhawk app (ADR-180, #5444). Because the app opens it, the only listed
member of a review gate can still approve on GitHub.

The caller declares the exact head and every commit up to it as THEIR OWN
change. Fishhawk reads the list from GitHub and refuses any difference, and any
commit GitHub attributes to a bot, an app or another account. A commit GitHub
attributes to nobody is allowed and listed in unattributed_commits. One vouch
per commit is recorded under the caller's name, so the caller counts as author
when the approval is judged.

Who may call: a person signed in with GitHub (fishhawk token login) whose
token stores the account number and has write:stages. Static, run-bound, operator-agent and session
credentials are refused. Each commit's author must be that same GitHub account,
or an address GitHub links to nobody; a commit made as a bot is refused.

Which run: its workflow has exactly one stage, a human review with a required
pull request input and one approval gate with members, count 1 and
not: [author, agent]. Start it with fishhawk_start_run (human_led_change in this
repository), push the branch, then call this tool.

Repeat the same call after a retryable failure (after publication_pending, a
few minutes later). It continues where the last one stopped and never opens a
second pull request. After a new commit, call it with the new
head_sha and the full commit list: it declares the new head on the same pull
request, and leaves the title and text unchanged. Until then the merge is held
(publication_commit_undeclared).

It never approves, merges, queues, arms auto-merge, closes or pushes. It does
not adopt a pull request that somebody else opened.
`),
	}, resolver.publishPullRequest)
}

func (r *runResolver) publishPullRequest(ctx context.Context, _ *mcp.CallToolRequest, in PublishPullRequestInput) (*mcp.CallToolResult, PublishPullRequestOutput, error) {
	fail := func(err error) (*mcp.CallToolResult, PublishPullRequestOutput, error) {
		return nil, PublishPullRequestOutput{}, err
	}
	runID, err := uuid.Parse(in.RunID)
	if err != nil {
		return fail(fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err))
	}
	for _, sha := range append([]string{in.HeadSHA}, in.Commits...) {
		if !isFullObjectName(strings.TrimSpace(sha)) {
			return fail(fmt.Errorf("%q is not a full commit id: head_sha and every entry of commits must be 40 hex characters (64 for a SHA-256 repository); list them with `git rev-list <base_ref>..<head_sha>`", sha))
		}
	}
	res, err := r.api.PublishPullRequest(ctx, runID, in)
	if err != nil {
		return fail(fmt.Errorf("publish pull request: %w", err))
	}
	return nil, PublishPullRequestOutput{Result: *res, NextStep: publishPullRequestNextStep}, nil
}

// PublishPullRequest calls POST /v0/runs/{run_id}/publish-pull-request.
func (c *apiClient) PublishPullRequest(ctx context.Context, runID uuid.UUID, in PublishPullRequestInput) (*PublishPullRequestResult, error) {
	in.RunID = "" // the path names the run
	raw, err := json.Marshal(struct {
		RunID string `json:"run_id,omitempty"`
		PublishPullRequestInput
	}{PublishPullRequestInput: in})
	if err != nil {
		return nil, fmt.Errorf("marshal publish-pull-request: %w", err)
	}
	var res PublishPullRequestResult
	if err := c.do(ctx, http.MethodPost, "/v0/runs/"+runID.String()+"/publish-pull-request", raw, &res); err != nil {
		return nil, err
	}
	return &res, nil
}
