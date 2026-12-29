package githubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// checkRunsPerPage is GitHub's per_page ceiling for the check-runs listing.
const checkRunsPerPage = 100

// checkRunsPageCap bounds one listing at 5 pages (500 check runs); a ref with
// more is reported truncated rather than read to the end.
const checkRunsPageCap = 5

// CheckRunSummary is one check run as the check-runs listing reports it —
// names, states and forge timestamps only; no output text is read.
type CheckRunSummary struct {
	ID         int64
	Name       string
	Status     string // queued | in_progress | completed | waiting | requested | pending
	Conclusion string // empty until Status is completed
	// StartedAt / CompletedAt are nil when GitHub reports null.
	StartedAt   *time.Time
	CompletedAt *time.Time
	// CheckSuiteID groups re-run attempts: a re-run lands in the same suite,
	// while the same name in a different suite (another workflow, another
	// app) is a distinct check that happens to share the name.
	CheckSuiteID int64
	AppSlug      string
}

// checkRunFields holds the wire fields shared by both projections. Each
// projection decodes its own app object alongside these fields.
type checkRunFields struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	CheckSuite  struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

func (r checkRunFields) summary(appSlug string) CheckRunSummary {
	return CheckRunSummary{
		ID:           r.ID,
		Name:         r.Name,
		Status:       r.Status,
		Conclusion:   r.Conclusion,
		StartedAt:    r.StartedAt,
		CompletedAt:  r.CompletedAt,
		CheckSuiteID: r.CheckSuite.ID,
		AppSlug:      appSlug,
	}
}

// ListCheckRunsForRef lists every attempt for required-check classification
// and post-merge observation. Use ListForgeCheckRunsForRef for workflow and
// job attribution. Requires Checks read permission.
//
//	GET /repos/{owner}/{repo}/commits/{ref}/check-runs?filter=all&per_page=100&page=N
//
// A read error (including a missing count, array or positive check ID)
// discards all pages. A truncated result is incomplete evidence. Only a
// stable total matched by distinct rows within five pages, with no next link
// at the total, is complete. Non-2xx responses use classifyStatus.
func (c *Client) ListCheckRunsForRef(ctx context.Context, scope forge.CredentialScope, repo RepoRef, ref string) ([]CheckRunSummary, bool, error) {
	type row struct {
		checkRunFields
		App struct {
			Slug string `json:"slug"`
		} `json:"app"`
	}
	return listCheckRunsForRef(ctx, c, scope, repo, ref, func(_ *http.Request, r row) (int64, CheckRunSummary) {
		return r.ID, r.summary(r.App.Slug)
	})
}

// listCheckRunsForRef projects each typed row against the routed request
// that fetched it. Link is evidence only. Build every page locally.
func listCheckRunsForRef[Row, Summary any](ctx context.Context, c *Client, scope forge.CredentialScope, repo RepoRef, ref string,
	project func(*http.Request, Row) (int64, Summary),
) ([]Summary, bool, error) {
	installationID, err := installationIDForScope(scope)
	if err != nil {
		return nil, false, err
	}
	if c.Tokens == nil {
		return nil, false, errors.New("githubclient: client missing TokenProvider")
	}
	if repo.Owner == "" || repo.Name == "" {
		return nil, false, errors.New("githubclient: repo owner and name required")
	}
	if ref == "" {
		return nil, false, errors.New("githubclient: commit ref required")
	}

	base := c.endpoint("/repos/" + url.PathEscape(repo.Owner) +
		"/" + url.PathEscape(repo.Name) +
		"/commits/" + escapePath(ref) + "/check-runs")
	var out []Summary
	var total int
	seen := make(map[int64]bool)
	for page := 1; page <= checkRunsPageCap; page++ {
		q := url.Values{}
		q.Set("filter", "all")
		q.Set("per_page", strconv.Itoa(checkRunsPerPage))
		q.Set("page", strconv.Itoa(page))
		req, err := c.buildRequest(ctx, http.MethodGet, base+"?"+q.Encode(), nil, installationID)
		if err != nil {
			return nil, false, err
		}
		body, err := doCheckRunsPage[Row](c, req)
		if err != nil {
			return nil, false, err
		}
		if page == 1 {
			total = *body.TotalCount
		}
		// Validate the entire page even on a contradiction. A bad identity
		// makes the read fail, including after a duplicate or beyond the cap.
		duplicate := false
		for _, row := range body.CheckRuns {
			id, summary := project(req, row)
			if id <= 0 {
				return nil, false, errors.New("githubclient: decode check runs: positive check run id required")
			}
			if len(out) == checkRunsPageCap*checkRunsPerPage {
				continue
			}
			duplicate = duplicate || seen[id]
			seen[id] = true
			out = append(out, summary)
		}
		if duplicate || *body.TotalCount != total || len(body.CheckRuns) > checkRunsPerPage {
			return out, true, nil
		}
		if len(out) >= total {
			return out, len(out) > total || body.next, nil
		}
		if len(body.CheckRuns) < checkRunsPerPage {
			return out, true, nil
		}
	}
	return out, true, nil
}

type checkRunsResponse[Row any] struct {
	TotalCount *int  `json:"total_count"`
	CheckRuns  []Row `json:"check_runs"`
	next       bool
}

// Recognize next in quoted or bare relation parameters across Link headers.
var checkRunsNext = regexp.MustCompile(`(?i);\s*rel\s*=\s*(?:next\b|"(?:[^"]*\s)?next(?:\s[^"]*)?")`)

func doCheckRunsPage[Row any](c *Client, req *http.Request) (*checkRunsResponse[Row], error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("githubclient: list check runs: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := classifyStatus("list check runs", resp); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("githubclient: read check runs: %w", err)
	}
	var body checkRunsResponse[Row]
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("githubclient: decode check runs: %w", err)
	}
	if body.TotalCount == nil || *body.TotalCount < 0 {
		return nil, errors.New("githubclient: decode check runs: nonnegative total_count required")
	}
	if body.CheckRuns == nil {
		return nil, errors.New("githubclient: decode check runs: check_runs array required")
	}
	body.next = checkRunsNext.MatchString(strings.Join(resp.Header.Values("Link"), ","))
	return &body, nil
}
