package githubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// The two reads operator publication needs beyond CompareCommitsComplete and
// ListOpenPullRequestsByHead (ADR-180, #5444): whom GitHub attributes each
// commit to, and who opened a branch's pull requests.

// CompareAccount is a GitHub account as a REST response names it. The zero
// value means GitHub named nobody.
type CompareAccount struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

// CompareCommit is one commit of a comparison with the account GitHub
// attributes its author to.
type CompareCommit struct {
	SHA    string
	Author CompareAccount
}

// CommitComparison is one base...head comparison. Complete has the meaning
// CompareCommitsComplete gives it, and that every commit carries a whole author field. FilesChanged counts the files listed, at
// most 300.
type CommitComparison struct {
	Commits      []CompareCommit
	Complete     bool
	MergeBaseSHA string
	FilesChanged int
}

// CompareCommitsWithAuthors reads base...head with each commit's attribution.
func (c *Client) CompareCommitsWithAuthors(ctx context.Context, scope forge.CredentialScope,
	repo RepoRef, base, head string) (*CommitComparison, error) {
	if base == "" || head == "" {
		return nil, errors.New("githubclient: compare base and head required")
	}
	var body struct {
		TotalCommits json.RawMessage `json:"total_commits"`
		MergeBase    struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Commits []struct {
			SHA    string          `json:"sha"`
			Author json.RawMessage `json:"author"`
		} `json:"commits"`
		Files []struct{} `json:"files"`
	}
	if err := c.getRepoJSON(ctx, scope, repo, "compare commits with authors",
		"/compare/"+escapePath(base)+"..."+escapePath(head), &body); err != nil {
		return nil, err
	}
	out := &CommitComparison{MergeBaseSHA: body.MergeBase.SHA, FilesChanged: len(body.Files)}
	distinct, attributed := map[string]struct{}{}, true
	for _, cm := range body.Commits {
		one := CompareCommit{SHA: cm.SHA}
		// GitHub answers null, or an empty object, for nobody. No answer, or
		// half an account, is not that.
		var fields map[string]json.RawMessage
		if cm.Author == nil {
			attributed = false
		} else if err := errors.Join(json.Unmarshal(cm.Author, &fields), json.Unmarshal(cm.Author, &one.Author)); err != nil {
			return nil, fmt.Errorf("githubclient: decode commit author: %w", err)
		} else if a := one.Author; len(fields) > 0 && (a.Login == "" || a.Type == "" || a.ID <= 0) {
			attributed = false
		}
		if cm.SHA != "" {
			distinct[cm.SHA] = struct{}{}
		}
		out.Commits = append(out.Commits, one)
	}
	out.Complete = attributed && len(distinct) == len(body.Commits) && string(body.TotalCommits) == strconv.Itoa(len(distinct))
	return out, nil
}

// HeadPullRequest is one pull request of a branch, open or closed.
type HeadPullRequest struct {
	Number       int
	HTMLURL      string
	Title        string
	Body         string
	State        string
	Author       CompareAccount
	HeadRef      string
	HeadSHA      string
	HeadRepo     string
	BaseRef      string
	AutoMergeSet bool
}

// headPullRequestPage is the list endpoint's largest page, and
// headPullRequestPages the most pages read.
const (
	headPullRequestPage  = 100
	headPullRequestPages = 10
)

// ListPullRequestsByHead lists every pull request, open or closed, whose head
// is headBranch in repo itself. A list longer than headPullRequestPages is an
// error.
func (c *Client) ListPullRequestsByHead(ctx context.Context, scope forge.CredentialScope,
	repo RepoRef, headBranch string) ([]HeadPullRequest, error) {
	if headBranch == "" {
		return nil, errors.New("githubclient: head branch required")
	}
	q := url.Values{}
	q.Set("head", repo.Owner+":"+headBranch)
	q.Set("state", "all")
	q.Set("per_page", strconv.Itoa(headPullRequestPage))
	type item struct {
		Number  int             `json:"number"`
		HTMLURL string          `json:"html_url"`
		Title   string          `json:"title"`
		Body    *string         `json:"body"`
		State   string          `json:"state"`
		User    *CompareAccount `json:"user"`
		Head    struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		AutoMerge *struct{} `json:"auto_merge"`
	}
	out := []HeadPullRequest{}
	for page := 1; page <= headPullRequestPages; page++ {
		q.Set("page", strconv.Itoa(page))
		var body []item
		if err := c.getRepoJSON(ctx, scope, repo, "list pulls by head", "/pulls?"+q.Encode(), &body); err != nil {
			return nil, err
		}
		for _, p := range body {
			one := HeadPullRequest{Number: p.Number, HTMLURL: p.HTMLURL, Title: p.Title, State: p.State,
				HeadRef: p.Head.Ref, HeadSHA: p.Head.SHA, BaseRef: p.Base.Ref, AutoMergeSet: p.AutoMerge != nil}
			if p.Body != nil {
				one.Body = *p.Body
			}
			if p.User != nil {
				one.Author = *p.User
			}
			if p.Head.Repo != nil {
				one.HeadRepo = p.Head.Repo.FullName
			}
			out = append(out, one)
		}
		if len(body) < headPullRequestPage {
			return out, nil
		}
	}
	return nil, fmt.Errorf("githubclient: list pulls by head: more than %d pull requests on one branch", headPullRequestPage*headPullRequestPages)
}

// GetAccount reads the account that holds login now, with the installation's
// credential. GitHub matches the login without regard to case and answers with
// its own spelling.
func (c *Client) GetAccount(ctx context.Context, scope forge.CredentialScope, login string) (*CompareAccount, error) {
	if login == "" {
		return nil, errors.New("githubclient: login required")
	}
	var out CompareAccount
	if err := c.getJSON(ctx, scope, "get account", "/users/"+url.PathEscape(login), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// getRepoJSON decodes GET /repos/{owner}/{repo}<suffix> into out.
func (c *Client) getRepoJSON(ctx context.Context, scope forge.CredentialScope, repo RepoRef, what, suffix string, out any) error {
	if repo.Owner == "" || repo.Name == "" {
		return errors.New("githubclient: repo owner and name required")
	}
	return c.getJSON(ctx, scope, what, "/repos/"+url.PathEscape(repo.Owner)+"/"+url.PathEscape(repo.Name)+suffix, out)
}

// getJSON decodes GET <path> into out.
func (c *Client) getJSON(ctx context.Context, scope forge.CredentialScope, what, path string, out any) error {
	installationID, err := installationIDForScope(scope)
	if err != nil {
		return err
	}
	if c.Tokens == nil {
		return errors.New("githubclient: client missing TokenProvider")
	}
	req, err := c.buildRequest(ctx, http.MethodGet, c.endpoint(path), nil, installationID)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("githubclient: %s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := classifyStatus(what, resp); err != nil {
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("githubclient: decode %s: %w", what, err)
	}
	return nil
}
