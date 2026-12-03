package githubclient

// branchrules.go is the base up-to-date requirement read (ADR-150 D1, #5645):
// what a base branch requires before a pull request may merge into it, read
// from classic branch protection, the branch's active rules AND GitHub's
// merge-queue read (#5765). The merge train's effective-depth resolver clamps a
// base to depth 1 when either protection source requires the head to be up to
// date with the base, or when a merge queue applies. README.md § "Base
// up-to-date requirement read" is the contract.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// branchRulesMaxPages caps the rules listing. 10 pages of 100 is far past any
// real branch's active rule count; a listing still advertising a next page at
// the cap is an error (errBranchRulesPageCap), never a silently cut list.
const branchRulesMaxPages = 10

// errBranchRulesPageCap is GetBranchRules' refusal when the listing still
// advertises a next page after branchRulesMaxPages pages.
var errBranchRulesPageCap = errors.New("githubclient: get branch rules: listing exceeds the page cap")

// Rule types GET /repos/{owner}/{repo}/rules/branches/{branch} reports that the
// up-to-date requirement read interprets. Every other type is decoded and
// ignored.
const (
	branchRuleRequiredStatusChecks = "required_status_checks"
	branchRuleMergeQueue           = "merge_queue"
)

// BranchRule is one active rule applying to a branch, as GET
// /repos/{owner}/{repo}/rules/branches/{branch} reports it: repository and
// organization rulesets alike, active enforcement only.
type BranchRule struct {
	// Type is the rule type (for example "required_status_checks" or
	// "merge_queue").
	Type string
	// RulesetID is the ruleset that contributed the rule.
	RulesetID int64
	// StrictRequiredStatusChecksPolicy is a required_status_checks rule's
	// parameters.strict_required_status_checks_policy: the branch must be up
	// to date with the base before merging. False for every other type.
	StrictRequiredStatusChecksPolicy bool
}

// GetBranchRules lists every active rule applying to branch:
//
//	GET /repos/{owner}/{repo}/rules/branches/{branch}?per_page=100
//
// It follows the rel="next" Link header up to branchRulesMaxPages pages; a
// listing still advertising a next page at the cap returns
// errBranchRulesPageCap. A non-2xx status goes through classifyStatus, so 403
// is ErrForbidden and 404 is ErrNotFound: both are ERRORS here, never "no
// rules". An empty listing is nil, nil.
//
// Needs only metadata:read.
func (c *Client) GetBranchRules(ctx context.Context, scope forge.CredentialScope, repo RepoRef, branch string) ([]BranchRule, error) {
	installationID, err := installationIDForScope(scope)
	if err != nil {
		return nil, err
	}
	if c.Tokens == nil {
		return nil, errors.New("githubclient: client missing TokenProvider")
	}
	if repo.Owner == "" || repo.Name == "" {
		return nil, errors.New("githubclient: repo owner and name required")
	}
	if branch == "" {
		return nil, errors.New("githubclient: branch is required")
	}

	endpoint := c.endpoint("/repos/"+url.PathEscape(repo.Owner)+
		"/"+url.PathEscape(repo.Name)+
		"/rules/branches/"+url.PathEscape(branch)) + "?per_page=100"

	var out []BranchRule
	for pages := 0; endpoint != ""; pages++ {
		if pages == branchRulesMaxPages {
			return nil, fmt.Errorf("%w (%d pages)", errBranchRulesPageCap, branchRulesMaxPages)
		}
		req, err := c.buildRequest(ctx, http.MethodGet, endpoint, nil, installationID)
		if err != nil {
			return nil, err
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("githubclient: get branch rules: %w", err)
		}
		rules, next, err := decodeBranchRulesPage(resp)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, rules...)
		endpoint = next
	}
	return out, nil
}

// decodeBranchRulesPage handles one page of branch rules and returns the
// rel="next" page URL if Link advertises one.
func decodeBranchRulesPage(resp *http.Response) ([]BranchRule, string, error) {
	if err := classifyStatus("get branch rules", resp); err != nil {
		return nil, "", err
	}
	var body []struct {
		Type       string `json:"type"`
		RulesetID  int64  `json:"ruleset_id"`
		Parameters *struct {
			StrictRequiredStatusChecksPolicy bool `json:"strict_required_status_checks_policy"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, "", fmt.Errorf("githubclient: decode branch rules: %w", err)
	}
	out := make([]BranchRule, 0, len(body))
	for _, r := range body {
		rule := BranchRule{Type: r.Type, RulesetID: r.RulesetID}
		if r.Parameters != nil {
			rule.StrictRequiredStatusChecksPolicy = r.Parameters.StrictRequiredStatusChecksPolicy
		}
		out = append(out, rule)
	}
	return out, nextPageURL(resp.Header.Get("Link")), nil
}

// UpToDateRequirement is what a base branch requires of a pull request's head
// before it may merge, combined from classic protection and active rules.
type UpToDateRequirement struct {
	// ClassicStrict is classic protection's required_status_checks.strict.
	ClassicStrict bool
	// RulesetStrict is set when any active required_status_checks rule has
	// strict_required_status_checks_policy.
	RulesetStrict bool
	// MergeQueueRule is set when an active merge_queue rule applies OR GitHub
	// reports a merge queue for the branch (GraphQL Repository.mergeQueue),
	// which covers a queue required only through classic branch protection
	// (#5765).
	MergeQueueRule bool
}

// Required reports whether the base requires its pull requests to be up to
// date with it, from any source.
func (r UpToDateRequirement) Required() bool {
	return r.ClassicStrict || r.RulesetStrict || r.MergeQueueRule
}

// ReadBaseUpToDateRequirement reads branch's up-to-date requirement from three
// sources, sequentially and fail-fast: classic protection, the rules listing,
// then GetBranchMergeQueue. A classic-protection 404 means the branch is not
// classically protected (ClassicStrict false, no error); every other classic
// failure is returned. The rules listing is then always read, and every failure
// of it is returned. The merge-queue read is then always made (even when a
// merge_queue rule already applied), and every failure of it is returned. A
// caller must treat any error as "requirement unreadable", never as "not
// required".
func (c *Client) ReadBaseUpToDateRequirement(ctx context.Context, scope forge.CredentialScope, repo RepoRef, branch string) (UpToDateRequirement, error) {
	var out UpToDateRequirement
	classic, classicErr := c.GetBranchProtection(ctx, scope, repo, branch)
	if errors.Is(classicErr, ErrNotFound) {
		classic, classicErr = &BranchProtection{}, nil
	}
	if classicErr != nil {
		return UpToDateRequirement{}, classicErr
	}
	out.ClassicStrict = classic.RequiredStatusChecksStrict

	rules, err := c.GetBranchRules(ctx, scope, repo, branch)
	if err != nil {
		return UpToDateRequirement{}, err
	}
	for _, rule := range rules {
		switch rule.Type {
		case branchRuleRequiredStatusChecks:
			if rule.StrictRequiredStatusChecksPolicy {
				out.RulesetStrict = true
			}
		case branchRuleMergeQueue:
			out.MergeQueueRule = true
		}
	}

	queued, queueErr := c.GetBranchMergeQueue(ctx, scope, repo, branch)
	if queueErr != nil {
		return UpToDateRequirement{}, queueErr
	}
	if queued {
		out.MergeQueueRule = true
	}
	return out, nil
}

// branchMergeQueueQuery reads the merge queue GitHub reports for one branch
// (GraphQL Repository.mergeQueue).
const branchMergeQueueQuery = `query($owner: String!, $name: String!, $branch: String!) {
  repository(owner: $owner, name: $name) {
    mergeQueue(branch: $branch) { id }
  }
}`

// GetBranchMergeQueue reports whether GitHub has a merge queue for branch, with
// ONE GraphQL query on the run's installation token:
//
//	repository(owner, name) { mergeQueue(branch: $branch) { id } }
//
// Repository.mergeQueue is "the merge queue for a specified branch"
// (https://docs.github.com/en/graphql/reference/objects#repository): it reports
// the branch's queue whatever configured it, a ruleset merge_queue rule OR
// classic branch protection's "Require merge queue". The REST rules listing
// (https://docs.github.com/en/rest/repos/rules#get-rules-for-a-branch) lists
// ruleset rules only, so it misses the classic case (#5765).
//
// A JSON null mergeQueue is (false, nil); a JSON object is (true, nil). Every
// other outcome is an error, never "no queue": a zero scope, missing
// TokenProvider, blank owner/name or blank branch is refused before any
// request; a transport error, a non-2xx (classifyStatus), a GraphQL `errors`
// envelope (ErrValidation, e.g. a GHES without the field), a null repository
// (ErrNotFound), a mergeQueue key absent from the repository object, or a
// mergeQueue that is not an object fails closed.
func (c *Client) GetBranchMergeQueue(ctx context.Context, scope forge.CredentialScope, repo RepoRef, branch string) (bool, error) {
	installationID, err := installationIDForScope(scope)
	if err != nil {
		return false, err
	}
	if c.Tokens == nil {
		return false, errors.New("githubclient: client missing TokenProvider")
	}
	if repo.Owner == "" || repo.Name == "" {
		return false, errors.New("githubclient: repo owner and name required")
	}
	if branch == "" {
		return false, errors.New("githubclient: branch is required")
	}
	// A protection read must use the installation credential: ProjectsTokenRequested then reads false.
	ctx = context.WithValue(ctx, projectsTokenKey{}, false)
	var data struct {
		Repository *struct {
			MergeQueue json.RawMessage `json:"mergeQueue"`
		} `json:"repository"`
	}
	if err := c.doGraphQL(ctx, installationID, branchMergeQueueQuery, map[string]any{
		"owner":  repo.Owner,
		"name":   repo.Name,
		"branch": branch,
	}, &data); err != nil {
		return false, fmt.Errorf("githubclient: get branch merge queue: %w", err)
	}
	if data.Repository == nil {
		return false, fmt.Errorf("%w: get branch merge queue: repository %s/%s not visible", ErrNotFound, repo.Owner, repo.Name)
	}
	raw := data.Repository.MergeQueue
	if len(raw) == 0 {
		return false, fmt.Errorf("githubclient: get branch merge queue: repository %s/%s: mergeQueue absent from the response", repo.Owner, repo.Name)
	}
	if string(raw) == "null" {
		return false, nil
	}
	var queue map[string]json.RawMessage
	if err := json.Unmarshal(raw, &queue); err != nil {
		return false, fmt.Errorf("githubclient: get branch merge queue: repository %s/%s: decode mergeQueue: %w", repo.Owner, repo.Name, err)
	}
	return true, nil
}
