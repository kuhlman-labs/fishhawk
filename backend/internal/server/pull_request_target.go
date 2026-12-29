package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// GitHubPullRequestTarget is the one strict reading of a GitHub run's pull
// request link: <webHost>/<owner>/<name>/pull/<number> over http or https and
// nothing else, naming runRow's own repository. Host, owner and name compare
// without regard to case. The returned repository is runRow.Repo. Every refusal
// wraps forge.ErrPullRequestNotMergeable: nothing was sent to the forge.
func GitHubPullRequestTarget(runRow *run.Run, prURL, webHost string) (forge.RepoRef, int, error) {
	repo, number, refusal := gitHubPullRequestTarget(runRow, prURL, webHost)
	if refusal != "" {
		return forge.RepoRef{}, 0, fmt.Errorf("%w: %s", forge.ErrPullRequestNotMergeable, refusal)
	}
	return repo, number, nil
}

// gitHubPullRequestTarget is GitHubPullRequestTarget with the bare refusal text,
// empty on success. A mismatch states the way out first: the runner keeps only
// the first 256 bytes of an error answer.
func gitHubPullRequestTarget(runRow *run.Run, prURL, webHost string) (_ forge.RepoRef, _ int, refusal string) {
	refuse := func(why string) (forge.RepoRef, int, string) { return forge.RepoRef{}, 0, why }
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return refuse(fmt.Sprintf("the run's repository %q is not owner/name", runRow.Repo))
	}
	want := "https://" + webHost + "/" + repo.String() + "/pull/<number>"
	u, err := url.Parse(prURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || strings.ContainsAny(prURL, "?#%\\") {
		return refuse(fmt.Sprintf("the pull request link %q is not %s", prURL, want))
	}
	segs := strings.Split(u.Path, "/") // "", owner, name, "pull", number
	if len(segs) != 5 || segs[0] != "" || segs[3] != "pull" {
		return refuse(fmt.Sprintf("the pull request link %q is not %s", prURL, want))
	}
	number, err := strconv.Atoi(segs[4])
	if err != nil || number <= 0 || strconv.Itoa(number) != segs[4] {
		return refuse(fmt.Sprintf("the pull request link %q is not %s", prURL, want))
	}
	if githubclient.LinkHost(u) != webHost || !strings.EqualFold(segs[1], repo.Owner) || !strings.EqualFold(segs[2], repo.Name) {
		return refuse(fmt.Sprintf("if the repository was renamed or moved, start a new run under its current name: "+
			"the pull request link names %s/%s/%s, but this run belongs to %s/%s",
			u.Host, segs[1], segs[2], webHost, repo))
	}
	return repo, number, ""
}

// gitLabMergeRequestTarget reads a GitLab run's merge request link:
// <instance>/<project path>[/-]/merge_requests/<iid> over http or https and
// nothing else, naming runRow's own project. The host is not compared: the
// server may know the instance only by an internal address, and the merge and
// the poll reach the forge by its configured address and the run's project id.
// refusal is empty on success.
func gitLabMergeRequestTarget(runRow *run.Run, prURL string) (iid int, refusal string) {
	want := "https://<gitlab host>/" + runRow.Repo + "/-/merge_requests/<iid>"
	u, err := url.Parse(prURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || strings.ContainsAny(prURL, "?#%\\") {
		return 0, fmt.Sprintf("the merge request link %q is not %s", prURL, want)
	}
	family, _, project, iid, _ := classifyPRURL(prURL)
	if family != observationForgeGitLab || !strings.HasSuffix(u.Path, "/merge_requests/"+strconv.Itoa(iid)) {
		return 0, fmt.Sprintf("the merge request link %q is not %s", prURL, want)
	}
	if !gitLabLinkNamesProject(project, runRow.Repo) {
		return 0, fmt.Sprintf("if the project was renamed or moved, start a new run under its current path: "+
			"the merge request link names %s, but this run belongs to %s", project, runRow.Repo)
	}
	return iid, ""
}

// gitLabLinkNamesProject reports whether the project path read from a merge
// request link is repo, without regard to case. A longer path that ends in repo
// passes too: an instance served under a path (https://host/gitlab/group/project)
// reads the same as a parent group, and the server does not always know which it
// is. That is safe because the link supplies only the number: a webhook settles
// by project id, and the merge and the poll compare the whole path.
func gitLabLinkNamesProject(project, repo string) bool {
	return repo != "" && strings.HasSuffix("/"+strings.ToLower(project), "/"+strings.ToLower(repo))
}

// refusePullRequestTarget checks an opened-pull-request upload before anything
// is stored: a GitHub run's link must pass GitHubPullRequestTarget, a GitLab
// run's gitLabMergeRequestTarget, and each must carry the reported number. A
// run of any other forge is not judged: no link of it can be merged
// (resolveObservationTarget). The answer is a 409,
// not a 400 pull_request_invalid: the runner fails a 400 as category B, while a
// 409 stays category C with its pull request checkpoint, so a retry does not
// repeat the agent's work. A replay of an upload this stage already stored
// passes unjudged: it must stay idempotent when the forge host changed or
// cannot be resolved. It reports true when it wrote the response.
func (s *Server) refusePullRequestTarget(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, contentHash string, pr *pullRequestBody) bool {
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"load the run for the pull request link check failed", map[string]any{"error": err.Error()})
		return true
	}
	var webHost, refusal string
	var hostErr error
	var number int
	switch observationForgeID(runRow.InstallationRef) {
	case observationForgeGitHub:
		if webHost, hostErr = s.gitHubWebHost(r.Context(), runRow); hostErr == nil {
			_, number, refusal = gitHubPullRequestTarget(runRow, pr.PRURL, webHost)
		}
	case observationForgeGitLab:
		number, refusal = gitLabMergeRequestTarget(runRow, pr.PRURL)
	default:
		return false
	}
	if hostErr == nil {
		if refusal == "" && number != pr.PRNumber {
			refusal = fmt.Sprintf("the pull request link names number %d, but pr_number is %d", number, pr.PRNumber)
		}
		if refusal == "" {
			return false
		}
	}
	if _, err := s.cfg.ArtifactRepo.GetByHash(r.Context(), stageID, contentHash); err == nil {
		return false
	} else if !errors.Is(err, artifact.ErrNotFound) {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"look up a stored upload for the pull request link check failed", map[string]any{"error": err.Error()})
		return true
	}
	if hostErr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"resolve the forge host for the pull request link check failed", map[string]any{"error": hostErr.Error()})
		return true
	}
	s.writeError(w, r, http.StatusConflict, "pull_request_target_mismatch",
		refusal+"; nothing was recorded",
		map[string]any{"run_id": runID.String(), "repo": runRow.Repo, "forge_host": webHost, "pr_url": pr.PRURL, "pr_number": pr.PRNumber})
	return true
}

// gitHubWebHost is the browser host of a GitHub-family run's forge. A server
// with no GitHub client merges nothing on GitHub; it reads the public default.
func (s *Server) gitHubWebHost(ctx context.Context, runRow *run.Run) (string, error) {
	gh := s.cfg.GitHub
	if gh == nil {
		gh = &githubclient.Client{}
	}
	var scope forge.CredentialScope
	if runRow.InstallationID != nil && *runRow.InstallationID != 0 {
		scope = forge.FromGitHubInstallationID(*runRow.InstallationID)
	}
	return gh.WebHost(ctx, scope)
}

// foreignPullRequestLink reports whether a GitHub-family run's terminal pull
// request state came from a link that does not name the run's own repository on
// its own forge, so it must not settle the run. An empty prURL carries no link
// to compare. When the forge host cannot be resolved, repository and forge
// family decide: settlement records what already happened, and a webhook is not
// delivered twice, so a passing fault must not leave a merged run open.
func (s *Server) foreignPullRequestLink(ctx context.Context, target *run.Run, prURL string) bool {
	if prURL == "" || observationForgeID(target.InstallationRef) != observationForgeGitHub {
		return false
	}
	family, _, project, _, _ := classifyPRURL(prURL)
	u, err := url.Parse(prURL)
	if err != nil || u.Host == "" || family != observationForgeGitHub || !strings.EqualFold(project, target.Repo) {
		return true
	}
	webHost, err := s.gitHubWebHost(ctx, target)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull_request closed: the forge host could not be resolved; settling on the repository alone",
			slog.String("run_id", target.ID.String()), slog.String("error", err.Error()))
		return false
	}
	return githubclient.LinkHost(u) != webHost
}
