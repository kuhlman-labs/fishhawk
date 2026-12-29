package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Operator publication (ADR-180, #5444): POST /v0/runs/{run_id}/publish-pull-request
// opens the pull request of a human-led run as the app, for commits the calling
// operator declares as their own. operator_publication_hold.go is the merge
// half and reads the rows written here.
//
// Order (point 4): every read that can refuse, then the started row, then one
// vouch per commit, then the pull request, then the settled row, then a second
// look at the head, then the link. All of it runs under the run's merge lock,
// so two calls take turns and no merge of this run is judged in between. A
// repeated call for the same head continues the recorded attempt.
//
// It never approves, merges, queues, arms auto-merge, closes or pushes
// (point 7).

const (
	publicationMaxCommits    = 250 // the forge lists no more in one comparison
	publicationMaxTitleRunes = 256
	publicationMaxBodyBytes  = 60000
	publicationMaxNoteBytes  = 4000
	publicationMaxRequest    = 256 << 10

	// publicationMarkerName is in the pull request text of every publication.
	// It names the run, so a repeated call recognizes the pull request it
	// opened before it could record the number.
	publicationMarkerName = "fishhawk-publication"
)

// publishPullRequestRequest is the caller's declaration (ADR-180 point 3).
type publishPullRequestRequest struct {
	Branch  string   `json:"branch"`
	BaseRef string   `json:"base_ref"`
	HeadSHA string   `json:"head_sha"`
	Commits []string `json:"commits"`
	Reason  string   `json:"reason"`
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	// VerificationClaim is what the caller says they checked. It is recorded as
	// their claim and never read as a verification (point 8).
	VerificationClaim string `json:"verification_claim"`
}

type publishPullRequestResponse struct {
	RunID               string   `json:"run_id"`
	PublicationSequence int64    `json:"publication_sequence"`
	PRNumber            int      `json:"pr_number"`
	PRURL               string   `json:"pr_url"`
	Branch              string   `json:"branch"`
	BaseRef             string   `json:"base_ref"`
	HeadSHA             string   `json:"head_sha"`
	Created             bool     `json:"created"`
	VouchedCommits      []string `json:"vouched_commits"`
	// UnattributedCommits are the commits GitHub attributes to no account. Only
	// the caller's declaration says who wrote them.
	UnattributedCommits []string `json:"unattributed_commits"`
}

// publicationRefusal is one answer other than success. cause is logged and
// never rendered.
type publicationRefusal struct {
	status  int
	code    string
	msg     string
	details map[string]any
	cause   error
}

func refusePublication(code, msg string, details map[string]any) *publicationRefusal {
	return &publicationRefusal{status: http.StatusConflict, code: code, msg: msg, details: details}
}

// publicationRetry is a failed read or write. The caller repeats the same call.
func publicationRetry(status int, code, what string, cause error) *publicationRefusal {
	return &publicationRefusal{status: status, code: code, cause: cause, details: map[string]any{"retryable": true},
		msg: what + ". Repeat the same call; it continues where this one stopped and never opens a second pull request."}
}

func (s *Server) writePublicationRefusal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, p *publicationRefusal) {
	details := map[string]any{"run_id": runID.String()}
	for k, v := range p.details {
		details[k] = v
	}
	if p.cause != nil {
		details[internalCauseKey] = sanitizeForgeReadDetail("", p.cause.Error())
	}
	s.writeError(w, r, p.status, p.code, p.msg, details)
}

// publicationCaller admits only a person's device-login token that stores the
// GitHub account number and carries write:stages (ADR-180 point 2). That record
// also allows OAuth tokens, which do not store the number yet. The
// refusals are an allow-list: a credential kind added later is refused.
func publicationCaller(id Identity) (login string, refusal *publicationRefusal) {
	forbidden := func(code, msg string) (string, *publicationRefusal) {
		return "", &publicationRefusal{status: http.StatusForbidden, code: code, msg: msg}
	}
	if id.IsAnonymous() {
		return "", &publicationRefusal{status: http.StatusUnauthorized, code: "authentication_required", msg: "an authenticated token is required"}
	}
	if isAgentSubject(id.Subject) {
		return forbidden("agent_token_forbidden", "an agent or service credential may not publish; operator publication declares a person's own commits (ADR-180)")
	}
	kind := approvalCredentialKind(id)
	login, ok := strings.CutPrefix(id.Subject, "github:")
	if kind == identity.CredentialOAuthAS {
		return forbidden("forge_identity_required",
			"operator publication cannot use a token of Fishhawk's OAuth server yet, because that token does not record your GitHub account number. Sign in with `fishhawk token login` and call with that token.")
	}
	if kind != identity.CredentialDeviceFlow || !ok || !publicationLoginValid(login) || (id.forgeProvider != "" && id.forgeProvider != "github") {
		return forbidden("forge_identity_required",
			"operator publication needs a credential that a GitHub sign-in issued to a person; an operator-minted (static) token, a browser session and an unrecorded credential are refused (ADR-180). Sign in with `fishhawk token login`, then repeat the call.")
	}
	if id.forgeUserID <= 0 || id.forgeHost == "" {
		return forbidden("forge_identity_required",
			"this token does not record your GitHub account number, for example because it was issued before Fishhawk stored it. Sign in again with `fishhawk token login`, then repeat the call.")
	}
	if !hasScope(id, "write:stages") {
		return "", &publicationRefusal{status: http.StatusForbidden, code: "insufficient_scope",
			msg: "token is missing required scope: write:stages", details: map[string]any{"required_scope": "write:stages"}}
	}
	return login, nil
}

// normalize trims and checks the declaration. It returns the invalid field.
func (p *publishPullRequestRequest) normalize() (field, problem string) {
	p.Reason, p.Title = strings.TrimSpace(p.Reason), strings.TrimSpace(p.Title)
	p.VerificationClaim = strings.TrimSpace(p.VerificationClaim)
	p.HeadSHA = strings.ToLower(strings.TrimSpace(p.HeadSHA))
	switch {
	case !validPersistBranch(p.Branch) || strings.HasPrefix(p.Branch, "refs/"):
		return "branch", "branch must be a plain branch name in the run's repository"
	case !validPersistBranch(p.BaseRef) || strings.HasPrefix(p.BaseRef, "refs/"):
		return "base_ref", "base_ref must be a plain branch name, for example main"
	case p.Branch == p.BaseRef:
		return "branch", "branch and base_ref must differ"
	case strings.HasPrefix(p.Branch, "fishhawk/"):
		return "branch", "a branch under fishhawk/ belongs to a run and is not published by an operator"
	case !isDeployCommitSHA(p.HeadSHA):
		return "head_sha", "head_sha must be the full commit id (40 or 64 hex characters)"
	case len(p.Commits) == 0 || len(p.Commits) > publicationMaxCommits:
		return "commits", fmt.Sprintf("commits must list every commit between the base branch and head_sha, 1 to %d", publicationMaxCommits)
	case p.Reason == "" || len(p.Reason) > publicationMaxNoteBytes || !utf8.ValidString(p.Reason):
		return "reason", fmt.Sprintf("reason is required, at most %d bytes: it says why these commits are your own change", publicationMaxNoteBytes)
	case len(p.VerificationClaim) > publicationMaxNoteBytes || !utf8.ValidString(p.VerificationClaim):
		return "verification_claim", fmt.Sprintf("verification_claim must be at most %d bytes", publicationMaxNoteBytes)
	case p.Title == "" || utf8.RuneCountInString(p.Title) > publicationMaxTitleRunes || !utf8.ValidString(p.Title) || strings.ContainsAny(p.Title, "\r\n"):
		return "title", fmt.Sprintf("title is required: one line of at most %d characters", publicationMaxTitleRunes)
	case len(p.Body) > publicationMaxBodyBytes || !utf8.ValidString(p.Body) || strings.Contains(p.Body, publicationMarkerName):
		return "body", fmt.Sprintf("body must be at most %d bytes and must not contain %q", publicationMaxBodyBytes, publicationMarkerName)
	}
	seen := map[string]bool{}
	for i, c := range p.Commits {
		c = strings.ToLower(strings.TrimSpace(c))
		if !isDeployCommitSHA(c) || seen[c] {
			return "commits", fmt.Sprintf("commits[%d] must be a full commit id listed once", i)
		}
		p.Commits[i], seen[c] = c, true
	}
	if !seen[p.HeadSHA] {
		return "commits", "commits must include head_sha"
	}
	return "", ""
}

// handlePublishPullRequest implements POST /v0/runs/{run_id}/publish-pull-request.
func (s *Server) handlePublishPullRequest(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	login, refusal := publicationCaller(id)
	if refusal != nil {
		s.writeError(w, r, refusal.status, refusal.code, refusal.msg, refusal.details)
		return
	}
	// The lock is required: without it two calls could both create.
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil || s.cfg.ArtifactRepo == nil || s.cfg.GitHub == nil || s.cfg.MergeQueue == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "publication_unconfigured",
			"operator publication requires the run, audit, artifact and merge-queue stores and the GitHub client", nil)
		return
	}
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	var req publishPullRequestRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, publicationMaxRequest))
	dec.DisallowUnknownFields()
	if derr := dec.Decode(&req); derr != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must be JSON with branch, base_ref, head_sha, commits, reason and title", map[string]any{"error": derr.Error()})
		return
	}
	if _, derr := dec.Token(); !errors.Is(derr, io.EOF) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "request body must be one JSON object", nil)
		return
	}
	if field, problem := req.normalize(); field != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", problem, map[string]any{"field": field})
		return
	}

	acquireCtx, begun, stop := boundMergeLockAcquire(r.Context(), mergeRunLockAcquireTimeout)
	defer stop()
	var p *publication
	lockErr := s.withRunMergeLock(acquireCtx, runID, func(ctx context.Context) error {
		if !begun() {
			return errMergeLockAcquireTimedOut
		}
		p = &publication{s: s, id: id, login: login, req: req}
		refusal = p.run(ctx, runID)
		return nil
	})
	if p == nil {
		s.writePublicationRefusal(w, r, runID, publicationRetry(http.StatusServiceUnavailable, "publication_busy",
			"another publication or merge of this run holds its lock, so nothing was recorded", lockErr))
		return
	}
	if refusal != nil {
		s.writePublicationRefusal(w, r, runID, refusal)
		return
	}
	if lockErr != nil {
		s.writePublicationRefusal(w, r, runID, publicationRetry(http.StatusServiceUnavailable, "publication_lock_lapsed",
			"the run's lock ended early, so the result could not be confirmed", lockErr))
		return
	}
	if refusal = p.finish(r.Context()); refusal != nil {
		s.writePublicationRefusal(w, r, runID, refusal)
		return
	}
	status := http.StatusOK
	if p.resp.Created {
		status = http.StatusCreated
	}
	s.writeJSON(w, r, status, p.resp)
}

// publication is one call. Its fields are filled in the order run() reads them.
type publication struct {
	s     *Server
	id    Identity
	login string
	req   publishPullRequestRequest

	row   *run.Run
	stage *run.Stage
	scope forge.CredentialScope
	repo  forge.RepoRef
	app   string // the app's own login, "<slug>[bot]"

	compare      *githubclient.CommitComparison
	unattributed []string
	numbers      map[int]bool     // pull requests this run's own rows name
	open         []int64          // attempts of earlier calls with no recorded end
	asked        []publicationAsk // requests those attempts sent; one may have created a pull request
	asksRead     int64            // the run's newest request row when this call read them
	listed       []int            // the branch's pull requests, as last read
	fresh        bool             // this call wrote its attempt's started row
	sequence     int64            // the attempt this call works on, 0 before its started row
	opens        bool             // the run has no link or no open review gate yet
	resp         publishPullRequestResponse
}

func (p *publication) run(ctx context.Context, runID uuid.UUID) *publicationRefusal {
	if r := p.loadRun(ctx, runID); r != nil {
		return r
	}
	if r := p.checkAccount(ctx); r != nil {
		return r
	}
	if r := p.checkCommits(ctx); r != nil {
		return r
	}
	if r := p.loadAttempts(ctx); r != nil {
		return r
	}
	pr, r := p.findPullRequest(ctx)
	if r != nil {
		return r
	}
	if pr == nil && len(p.numbers) > 0 {
		return publicationUnreadable("GitHub does not list the pull request this run published", nil)
	}
	if pr == nil && len(p.asked) > 0 {
		return publicationPending() // never ask again: the first request may have worked
	}
	if r := p.checkLink(pr); r != nil {
		return r
	}
	if r := p.declare(ctx); r != nil {
		return r
	}
	if pr == nil {
		if pr, r = p.create(ctx); r != nil {
			return r
		}
	}
	return p.link(ctx, pr)
}

// checkLink refuses a run that is linked to another pull request than pr.
func (p *publication) checkLink(pr *githubclient.HeadPullRequest) *publicationRefusal {
	url := p.row.PullRequestURL
	if url == nil || *url == "" || (pr != nil && strings.EqualFold(*url, pr.HTMLURL)) {
		return nil
	}
	return refusePublication("publication_pull_request_mismatch",
		"this run is already linked to another pull request than the open one it published from this branch. Start a new run for another pull request.",
		map[string]any{"pr_url": *url})
}

// loadRun checks the run and its workflow (ADR-180 point 1).
func (p *publication) loadRun(ctx context.Context, runID uuid.UUID) *publicationRefusal {
	row, err := p.s.cfg.RunRepo.GetRun(ctx, runID)
	if errors.Is(err, run.ErrNotFound) {
		return &publicationRefusal{status: http.StatusNotFound, code: "run_not_found", msg: "no run with that id"}
	}
	if err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the run could not be read", err)
	}
	// The route's account check passes a run it could not read on to here.
	if row.AccountID != "" && row.AccountID != p.id.AccountID {
		return &publicationRefusal{status: http.StatusForbidden, code: "account_forbidden", msg: "this run belongs to a different workspace account"}
	}
	unsupported := func(msg string) *publicationRefusal {
		return refusePublication("publication_unsupported", msg, nil)
	}
	if row.State.IsTerminal() {
		return unsupported("the run is " + string(row.State) + "; start a new run to publish")
	}
	if observationForgeID(row.InstallationRef) != observationForgeGitHub || row.InstallationID == nil || *row.InstallationID == 0 {
		return unsupported("operator publication needs a run of a GitHub repository with the Fishhawk app installed")
	}
	declared, gate, err := forgeApprovalGateFor(row)
	if err != nil {
		return &publicationRefusal{status: http.StatusConflict, code: "publication_unsupported", msg: "the run's recorded workflow could not be read", cause: err}
	}
	if !declared || !operatorPublicationShape(gate.workflow) {
		return unsupported("this run's workflow does not admit operator publication. It must have exactly one stage: a human review with a required pull request input and one approval gate with a members list, count 1 and not: [author, agent] (ADR-180).")
	}
	stages, err := p.s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the run's stages could not be read", err)
	}
	if len(stages) != 1 || stages[0].Type != run.StageTypeReview || stages[0].ExecutorKind != run.ExecutorHuman || stages[0].State.IsTerminal() {
		return unsupported("the run does not have exactly one open human review stage")
	}
	repo, err := parseRepoOwnerName(row.Repo)
	if err != nil || !publicationRepoValid(row.Repo) {
		return unsupported("the run's repository is not a plain owner/name")
	}
	p.opens = row.PullRequestURL == nil || *row.PullRequestURL == "" || humanReviewFirstUninitialized(stages[0])
	p.row, p.stage, p.repo, p.scope = row, stages[0], repo, forge.FromGitHubInstallationID(*row.InstallationID)

	host, err := p.s.gitHubWebHost(ctx, row)
	if err != nil {
		return publicationUnreadable("the run's GitHub host could not be resolved", err)
	}
	if !strings.EqualFold(p.id.forgeHost, host) {
		return &publicationRefusal{status: http.StatusForbidden, code: "forge_identity_required",
			msg: "your sign-in belongs to another GitHub host than this run's repository"}
	}
	base, err := p.s.resolveRunDefaultBranch(ctx, row)
	if err != nil {
		return publicationUnreadable("the repository's default branch could not be read", err)
	}
	if p.req.BaseRef != base {
		return refusePublication("publication_base_unsupported", "operator publication targets the repository's default branch only",
			map[string]any{"base_ref": p.req.BaseRef, "default_branch": base})
	}
	app, err := p.s.cfg.GitHub.GetApp(ctx)
	if err != nil || app == nil || app.Slug == "" {
		return publicationUnreadable("the app's own identity could not be read", err)
	}
	p.app = app.Slug + "[bot]"
	return nil
}

// publicationUnreadable is a failed forge read. Nothing after it runs.
func publicationUnreadable(what string, err error) *publicationRefusal {
	return publicationRetry(http.StatusBadGateway, "publication_forge_error", what, err)
}

// checkHead reads the branch in the run's own repository.
func (p *publication) checkHead(ctx context.Context) *publicationRefusal {
	sha, found, err := p.s.cfg.GitHub.GetBranchSHA(ctx, p.scope, p.repo, p.req.Branch)
	if err != nil {
		return publicationUnreadable("the branch could not be read", err)
	}
	if !found {
		return refusePublication("publication_branch_not_found", "the run's repository has no such branch; push it there first", map[string]any{"branch": p.req.Branch})
	}
	if sha != p.req.HeadSHA {
		return p.headMoved(sha)
	}
	return nil
}

func (p *publication) headMoved(now string) *publicationRefusal {
	return refusePublication("publication_head_mismatch",
		"the branch head is not the declared head_sha. Check the new commits, then call again with the current head and its full commit list.",
		map[string]any{"head_sha": p.req.HeadSHA, "current_head_sha": now})
}

// checkAccount refuses a login that GitHub now gives to another account, or
// spells differently: approvals compare the recorded login with GitHub's.
func (p *publication) checkAccount(ctx context.Context) *publicationRefusal {
	account, err := p.s.cfg.GitHub.GetAccount(ctx, p.scope, p.login)
	if errors.Is(err, forge.ErrNotFound) {
		account, err = &githubclient.CompareAccount{}, nil // renamed, and nobody took the name
	}
	if err != nil {
		return publicationUnreadable("your GitHub account could not be read", err)
	}
	if account.Type != "User" || account.ID != p.id.forgeUserID || account.Login != p.login {
		return &publicationRefusal{status: http.StatusForbidden, code: "forge_identity_required",
			msg: "GitHub no longer has your account under the login this token names. Sign in again with `fishhawk token login`, then repeat the call."}
	}
	return nil
}

// checkCommits compares the declaration with the forge (ADR-180 point 3).
func (p *publication) checkCommits(ctx context.Context) *publicationRefusal {
	if r := p.checkHead(ctx); r != nil {
		return r
	}
	cmp, err := p.s.cfg.GitHub.CompareCommitsWithAuthors(ctx, p.scope, p.repo, p.req.BaseRef, p.req.HeadSHA)
	if err != nil {
		return publicationUnreadable("the branch's commits could not be read", err)
	}
	if !cmp.Complete {
		return refusePublication("publication_commits_incomplete",
			fmt.Sprintf("GitHub did not list every commit of this branch (it lists at most %d). Split the change, or repeat the call if the branch is shorter.", publicationMaxCommits), nil)
	}
	declared := map[string]bool{}
	for _, c := range p.req.Commits {
		declared[c] = true
	}
	var undeclared, refused []string
	for _, c := range cmp.Commits {
		if !declared[c.SHA] {
			undeclared = append(undeclared, c.SHA)
		}
		delete(declared, c.SHA)
		switch {
		case c.Author == (githubclient.CompareAccount{}):
			p.unattributed = append(p.unattributed, c.SHA)
		case c.Author.Type != "User" || !strings.EqualFold(c.Author.Login, p.login) || c.Author.ID != p.id.forgeUserID:
			refused = append(refused, c.SHA)
		}
	}
	if len(undeclared) > 0 || len(declared) > 0 {
		absent := make([]string, 0, len(declared))
		for c := range declared {
			absent = append(absent, c)
		}
		slices.Sort(absent)
		return refusePublication("publication_commits_mismatch",
			"the declared commits are not exactly the commits between the base branch and the head",
			map[string]any{"undeclared_commits": undeclared, "commits_not_on_branch": absent})
	}
	if len(refused) > 0 {
		return refusePublication("publication_commit_not_yours",
			"GitHub attributes these commits to a bot, an app or another account, so you cannot declare them as your own change. If one is a base update Fishhawk pushed, rebase your commits onto the base branch, push, and publish that head.",
			map[string]any{"commits": refused, "login": p.login})
	}
	if !isDeployCommitSHA(cmp.MergeBaseSHA) {
		return publicationUnreadable("the comparison names no merge base", nil)
	}
	p.compare = cmp
	return nil
}

// loadAttempts reads the run's own publications: which pull requests they name,
// and whether an attempt of this caller for exactly this declaration can be
// continued. Only the run's newest attempt is, so that its vouches stay the
// newest ones and name the head. A new verification claim, or a changed list
// of commits GitHub attributes to nobody, begins a new attempt, which records it.
// An attempt that ended without a pull request is not continued either: it counts as finished for the merge hold, which must see
// a new one while a pull request may be created. It still ties the run to its
// branch and base, because its vouches still count for that base.
func (p *publication) loadAttempts(ctx context.Context) *publicationRefusal {
	read := func(category string) ([]*audit.Entry, *publicationRefusal) {
		rows, err := p.s.cfg.AuditRepo.ListForRunByCategory(ctx, p.row.ID, category)
		if err != nil {
			return nil, publicationRetry(http.StatusInternalServerError, "internal_error", "the run's publication records could not be read", err)
		}
		return rows, nil
	}
	// The requests first: a request that this read shows then has its started
	// row in the next one, and create sees any later request.
	var err error
	if p.asked, err = p.readAsks(ctx); err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the run's publication records could not be read", err)
	}
	for _, a := range p.asked {
		p.asksRead = max(p.asksRead, a.sequence)
	}
	started, r := read(CategoryHumanLedPublicationStarted)
	if r != nil {
		return r
	}
	settled, r := read(CategoryHumanLedPublicationSettled)
	if r != nil {
		return r
	}
	p.numbers = map[int]bool{}
	named, notCreated := map[int64]bool{}, map[int64]bool{}
	for _, e := range settled {
		res, numbers, readable := readPublicationResult(e)
		if !readable {
			return refusePublication("publication_record_unreadable", "a publication record of this run is malformed; start a new run", nil)
		}
		for _, n := range numbers {
			p.numbers[n], named[res.Publication] = true, true
		}
		if len(numbers) == 0 && res.Outcome == publicationOutcomeNotCreated {
			notCreated[res.Publication] = true
		}
	}
	newest := int64(0)
	for _, e := range started {
		var prior struct {
			operatorPublicationStarted
			Claim        string   `json:"caller_verification_claim"`
			Unattributed []string `json:"unattributed_commits"`
		}
		if json.Unmarshal(e.Payload, &prior) != nil {
			return refusePublication("publication_record_unreadable", "a publication record of this run is malformed; start a new run", nil)
		}
		if !strings.EqualFold(prior.Repo, p.row.Repo) || prior.Branch != p.req.Branch || prior.BaseRef != p.req.BaseRef {
			return refusePublication("publication_branch_mismatch",
				"this run already published, or began to publish, another branch or base. A run publishes one pull request; start a new run for this branch.",
				map[string]any{"branch": prior.Branch, "base_ref": prior.BaseRef})
		}
		newest = max(newest, e.Sequence)
		if notCreated[e.Sequence] && !named[e.Sequence] {
			continue
		}
		if e.Sequence > p.sequence && publicationByPerson(e) && *e.ActorSubject == p.id.Subject &&
			prior.HeadSHA == p.req.HeadSHA && sameCommits(prior.Commits, p.req.Commits) && sameCommits(prior.Unattributed, p.unattributed) &&
			(p.req.VerificationClaim == "" || p.req.VerificationClaim == prior.Claim) {
			p.sequence = e.Sequence
		}
		if !named[e.Sequence] {
			p.open = append(p.open, e.Sequence)
		}
	}
	if p.sequence != newest {
		p.sequence = 0
	}
	p.asked = slices.DeleteFunc(p.asked, func(a publicationAsk) bool { return !slices.Contains(p.open, a.Publication) })
	return nil
}

// CategoryHumanLedPublicationRequested is written before each request to open
// the pull request. An attempt without such a row never asked GitHub, so it
// cannot have created one.
const CategoryHumanLedPublicationRequested = "human_led_publication_requested"

// publicationAsk is one such row: the attempt it belongs to, and the branch's
// pull requests that existed before the request.
type publicationAsk struct {
	Publication int64 `json:"publication_sequence"`
	Known       []int `json:"known_pull_requests"`
	// Digest is the SHA-256 of the random value in the request's text. The value
	// itself is stored nowhere, so a pull request that carries it was opened by
	// this request, or copies one that was.
	Digest string `json:"request_digest"`

	sequence int64
}

// readAsks reads the run's requests.
func (p *publication) readAsks(ctx context.Context) ([]publicationAsk, error) {
	rows, err := p.s.cfg.AuditRepo.ListForRunByCategory(ctx, p.row.ID, CategoryHumanLedPublicationRequested)
	if err != nil {
		return nil, err
	}
	var out []publicationAsk
	for _, e := range rows {
		a := publicationAsk{sequence: e.Sequence}
		if err := json.Unmarshal(e.Payload, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// mayHaveCreated reports whether an earlier request can have opened pull
// request n.
func (p *publication) mayHaveCreated(n int) bool {
	return slices.ContainsFunc(p.asked, func(a publicationAsk) bool { return !slices.Contains(a.Known, n) })
}

// openedByRequest reports whether pull request n carries this run's marker with
// the value of an earlier request that can have opened it.
func (p *publication) openedByRequest(n int, body string) bool {
	for _, m := range publicationMarker.FindAllStringSubmatch(body, -1) {
		digest := sha256Hex([]byte(m[2]))
		if m[1] == p.row.ID.String() && slices.ContainsFunc(p.asked, func(a publicationAsk) bool {
			return a.Digest == digest && !slices.Contains(a.Known, n)
		}) {
			return true
		}
	}
	return false
}

// publicationPending is the answer while an earlier request has no known
// result. Nothing proves that such a request created nothing, so the run never
// sends another one.
func publicationPending() *publicationRefusal {
	return &publicationRefusal{status: http.StatusServiceUnavailable, code: "publication_pending", details: map[string]any{"retryable": true},
		msg: "An earlier call began to ask GitHub for the pull request and recorded no clear answer, and GitHub does not show the pull request. Fishhawk cannot tell whether it was created. " +
			"It may still appear: repeat the same call after a few minutes, and Fishhawk finds and links it. Fishhawk does not ask a second time. " +
			"If it does not appear, publish the commits on a new branch from a new run, and close the first pull request if it shows up later."}
}

func sameCommits(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

var publicationMarker = regexp.MustCompile(`<!-- ` + publicationMarkerName + ` run=([0-9a-f-]{36}) request=([0-9a-f]{32}) -->`)

func (p *publication) marker(request string) string {
	return "<!-- " + publicationMarkerName + " run=" + p.row.ID.String() + " request=" + request + " -->"
}

// findPullRequest returns the open pull request this run published from the
// branch, nil when there is none. It refuses one opened by anyone else, and one
// this run published that is closed, retargeted or set to merge by itself.
//
// A recorded number proves ownership. Without one, the app must be the author,
// an earlier call of this run must have asked GitHub and recorded no result, the
// pull request must be newer than that request, and it must carry this run's
// marker with that request's random value. A request that was never sent showed
// its value to nobody, so an edited marker cannot claim for it.
func (p *publication) findPullRequest(ctx context.Context) (*githubclient.HeadPullRequest, *publicationRefusal) {
	all, err := p.s.cfg.GitHub.ListPullRequestsByHead(ctx, p.scope, p.repo, p.req.Branch)
	if err != nil {
		return nil, publicationUnreadable("the branch's pull requests could not be read", err)
	}
	var mine *githubclient.HeadPullRequest
	var unclear, foreign *publicationRefusal
	p.listed = []int{}
	for i := range all {
		pr := &all[i]
		at := map[string]any{"pr_number": pr.Number, "pr_url": pr.HTMLURL}
		p.listed = append(p.listed, pr.Number)
		candidate := pr.Author.Type == "Bot" && strings.EqualFold(pr.Author.Login, p.app) && p.mayHaveCreated(pr.Number)
		byMarker := candidate && p.openedByRequest(pr.Number, pr.Body)
		switch {
		case !p.numbers[pr.Number] && !byMarker:
			if candidate {
				unclear = refusePublication("publication_pull_request_ambiguous",
					"an earlier call did not record whether it opened a pull request, and the app has since opened this one without this run's mark. Close it if it is open, then publish another branch from a new run.", at)
			} else if pr.State != "closed" {
				foreign = refusePublication("publication_pull_request_foreign",
					"another pull request of this branch is open and this run did not open it. Fishhawk does not adopt it; close it, or publish another branch.", at)
			}
		case pr.State != "open":
			return nil, refusePublication("publication_pull_request_closed", "the pull request this run published is closed; start a new run", at)
		case pr.BaseRef != p.req.BaseRef:
			at["base_ref"] = pr.BaseRef
			return nil, refusePublication("publication_base_changed", "the published pull request now targets another base branch; restore the base first", at)
		case pr.AutoMergeSet:
			return nil, publicationAutoMerge(pr)
		case mine != nil:
			return nil, refusePublication("publication_pull_request_ambiguous", "this run has more than one open pull request on the branch", at)
		default:
			mine = pr
		}
	}
	switch {
	case foreign != nil:
		return nil, foreign
	case unclear != nil && (mine == nil || !p.numbers[mine.Number]):
		return nil, unclear
	case mine != nil && !p.numbers[mine.Number]:
		if r := p.checkNotElsewhere(ctx, mine.Number); r != nil {
			return nil, r
		}
	}
	return mine, nil
}

func publicationAutoMerge(pr *githubclient.HeadPullRequest) *publicationRefusal {
	return refusePublication("publication_auto_merge_enabled", "the published pull request is set to merge automatically; switch that off first",
		map[string]any{"pr_number": pr.Number, "pr_url": pr.HTMLURL})
}

// checkNotElsewhere refuses to take pull request number by its marker when
// another run recorded it, or asked GitHub for one on the same branch and
// recorded no result.
func (p *publication) checkNotElsewhere(ctx context.Context, number int) *publicationRefusal {
	rows, err := p.s.publicationRows(ctx)
	if err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the publication records could not be read", err)
	}
	type attempt struct {
		run      uuid.UUID
		sequence int64
	}
	ended, asked, recorded := map[attempt]bool{}, map[attempt]bool{}, map[uuid.UUID]bool{}
	for _, e := range rows {
		if e != nil && e.RunID != nil && e.Category == CategoryHumanLedPublicationRequested {
			var a publicationAsk
			if json.Unmarshal(e.Payload, &a) == nil {
				asked[attempt{*e.RunID, a.Publication}] = true
			}
		}
		if e != nil && e.RunID != nil && e.Category == CategoryHumanLedPublicationSettled {
			res, named, readable := readPublicationResult(e)
			recorded[*e.RunID] = recorded[*e.RunID] || slices.Contains(named, number)
			if readable && (len(named) > 0 || res.Outcome == publicationOutcomeNotCreated) {
				ended[attempt{*e.RunID, res.Publication}] = true
			}
		}
	}
	for _, e := range rows {
		if e == nil || e.Category != CategoryHumanLedPublicationStarted || (e.RunID != nil && *e.RunID == p.row.ID) ||
			(e.RunID != nil && !recorded[*e.RunID] && (ended[attempt{*e.RunID, e.Sequence}] || !asked[attempt{*e.RunID, e.Sequence}])) {
			continue
		}
		var other operatorPublicationStarted
		if json.Unmarshal(e.Payload, &other) != nil || (strings.EqualFold(other.Repo, p.row.Repo) && other.Branch == p.req.Branch) {
			return refusePublication("publication_pull_request_ambiguous",
				"another run published this branch or asked GitHub to, so the open pull request cannot be assigned to this run. Publish another branch from a new run.", nil)
		}
	}
	return nil
}

// append writes one row by the caller.
func (p *publication) append(ctx context.Context, category string, stage *uuid.UUID, payload map[string]any) (*audit.Entry, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	kind, subject := audit.ActorUser, p.id.Subject
	return p.s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: p.row.ID, StageID: stage, Timestamp: time.Now().UTC(), Category: category,
		ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	})
}

// declare records the intent and one vouch per commit, skipping what an earlier
// call already recorded.
func (p *publication) declare(ctx context.Context) *publicationRefusal {
	failed := func(what string, err error) *publicationRefusal {
		return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", what+", so no pull request was created or linked", err)
	}
	if p.sequence == 0 {
		payload := map[string]any{
			"run_id": p.row.ID.String(), "repo": p.row.Repo, "branch": p.req.Branch, "base_ref": p.req.BaseRef,
			"head_sha": p.req.HeadSHA, "commits": p.req.Commits, "unattributed_commits": p.unattributed,
			"reason": p.req.Reason, "credential_kind": approvalCredentialKind(p.id),
		}
		if p.req.VerificationClaim != "" {
			payload["caller_verification_claim"] = p.req.VerificationClaim
		}
		e, err := p.append(ctx, CategoryHumanLedPublicationStarted, nil, payload)
		if err != nil {
			return failed("the publication could not be recorded", err)
		}
		p.sequence, p.fresh = e.Sequence, true
	}
	rows, err := p.s.cfg.AuditRepo.ListForRunByCategory(ctx, p.row.ID, CategoryOperatorCommitVouched)
	if err != nil {
		return failed("the run's vouches could not be read", err)
	}
	vouched := map[string]bool{}
	for _, e := range rows {
		var v struct {
			SHA         string `json:"vouched_sha"`
			Publication int64  `json:"publication_sequence"`
		}
		if json.Unmarshal(e.Payload, &v) == nil && v.Publication == p.sequence && publicationByPerson(e) && *e.ActorSubject == p.id.Subject {
			vouched[v.SHA] = true
		}
	}
	// In the forge's order, head last: readers take the newest vouch as the head.
	for _, c := range p.compare.Commits {
		sha := c.SHA
		if vouched[sha] {
			continue
		}
		if _, err := p.append(ctx, CategoryOperatorCommitVouched, nil, map[string]any{
			"run_id": p.row.ID.String(), lineageVouchedSHAField: sha, "reason": p.req.Reason, vouchPublicationSequenceField: p.sequence,
		}); err != nil {
			return failed("a commit's vouch could not be recorded", err)
		}
	}
	return nil
}

// create asks GitHub for the pull request once, and records that before it
// asks. An unclear answer leaves the attempt open, and the next call looks for
// the pull request.
func (p *publication) create(ctx context.Context) (*githubclient.HeadPullRequest, *publicationRefusal) {
	if r := p.checkHead(ctx); r != nil {
		// The attempt stays open: after a lapsed lock another call may be asking
		// for it. Publishing the new head ends it.
		return nil, r
	}
	unrecorded := func(err error) *publicationRefusal {
		return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", "the request could not be recorded, so GitHub was not asked", err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, unrecorded(err)
	}
	request := hex.EncodeToString(random)
	mine, err := p.append(ctx, CategoryHumanLedPublicationRequested, nil, map[string]any{
		"publication_sequence": p.sequence, "known_pull_requests": p.listed, "request_digest": sha256Hex([]byte(request)),
	})
	if err != nil {
		return nil, unrecorded(err)
	}
	// If the run's lock lapsed, another call may have asked meanwhile. Of two
	// new rows the first one asks.
	asks, err := p.readAsks(ctx)
	if err != nil {
		return nil, unrecorded(err)
	}
	for _, a := range asks {
		if a.sequence > p.asksRead && a.sequence < mine.Sequence {
			return nil, publicationPending()
		}
	}
	body := strings.TrimRight(p.req.Body, " \t\r\n")
	if body != "" {
		body += "\n\n"
	}
	body += "---\nOpened by Fishhawk for GitHub user `" + p.login + "`, who declared every commit as their own change (run `" + p.row.ID.String() + "`).\n" + p.marker(request)
	made, err := p.s.cfg.GitHub.CreatePullRequestOnce(ctx, p.scope, p.repo, p.req.Branch, p.req.BaseRef, p.req.Title, body)
	switch {
	case err == nil && made != nil && made.Number > 0 && made.HTMLURL != "":
		p.resp.Created = true
		return &githubclient.HeadPullRequest{Number: made.Number, HTMLURL: made.HTMLURL, Title: p.req.Title}, nil
	case errors.Is(err, forge.ErrPullRequestExists), errors.Is(err, forge.ErrValidation):
		// This request created nothing.
		pr, r := p.findPullRequest(ctx)
		if pr != nil {
			return pr, nil
		}
		if sr := p.settleNotCreated(ctx); sr != nil {
			return nil, sr
		}
		if r != nil {
			return nil, r
		}
		if errors.Is(err, forge.ErrPullRequestExists) {
			break // GitHub names one that its list does not show yet
		}
		return nil, &publicationRefusal{status: http.StatusConflict, code: "publication_forge_refused", cause: err,
			msg: "GitHub refused to open the pull request; the declaration is recorded and nothing was linked. The refusal: " + sanitizeForgeReadDetail("", err.Error())}
	}
	if err == nil {
		err = errors.New("the created pull request has no number or link")
	}
	return nil, publicationUnreadable("GitHub did not confirm the pull request", err)
}

// settleNotCreated ends this call's attempt after GitHub refused its request,
// so that it does not hold other merges of the branch. No earlier request is
// open then, because the run sends none while one is.
func (p *publication) settleNotCreated(ctx context.Context) *publicationRefusal {
	if err := p.settle(ctx, map[string]any{"publication_sequence": p.sequence, "outcome": publicationOutcomeNotCreated}); err != nil {
		return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", "no pull request was created, and that result could not be recorded", err)
	}
	return nil
}

// settle writes a settled row even when the request has ended.
func (p *publication) settle(ctx context.Context, payload map[string]any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err := p.append(ctx, CategoryHumanLedPublicationSettled, nil, payload)
	return err
}

// link records the result, confirms the head and links the pull request.
func (p *publication) link(ctx context.Context, pr *githubclient.HeadPullRequest) *publicationRefusal {
	host, err := p.s.gitHubWebHost(ctx, p.row)
	if err != nil {
		return publicationUnreadable("the run's GitHub host could not be resolved", err)
	}
	if _, number, refusal := gitHubPullRequestTarget(p.row, pr.HTMLURL, host); refusal != "" || number != pr.Number {
		return publicationUnreadable("GitHub returned a link that is not this pull request of the run's repository", errors.New(refusal))
	}
	// A run publishes one pull request, so it is the result of every attempt
	// that recorded none.
	if p.fresh {
		p.open = append(p.open, p.sequence)
	}
	for _, sequence := range p.open {
		if err := p.settle(ctx, map[string]any{"publication_sequence": sequence, "pr_number": pr.Number}); err != nil {
			return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", "the pull request is open, and its number could not be recorded", err)
		}
	}
	live, err := p.s.cfg.GitHub.GetPullRequest(ctx, p.scope, p.repo, pr.Number)
	if err != nil || live == nil {
		return publicationUnreadable("the pull request is open, and its head could not be confirmed", err)
	}
	if live.HeadSHA != p.req.HeadSHA {
		if r := p.checkHead(ctx); r != nil {
			return r
		}
		return publicationUnreadable("the pull request does not show the branch's new head yet", nil)
	}
	if live.State != "open" || live.HeadRef != p.req.Branch || live.BaseRef != p.req.BaseRef || !strings.EqualFold(live.HeadRepoFullName, p.row.Repo) {
		return refusePublication("publication_pull_request_changed", "the pull request changed while it was published, so it was not linked",
			map[string]any{"pr_number": pr.Number, "pr_url": pr.HTMLURL})
	}
	if live.AutoMergeSet {
		return publicationAutoMerge(pr)
	}
	if r := p.recordOpened(ctx, pr); r != nil {
		return r
	}
	// Read again: a pull request upload does not take the merge lock.
	if p.row, err = p.s.cfg.RunRepo.GetRun(ctx, p.row.ID); err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the pull request is open, and the run could not be read", err)
	}
	if r := p.checkLink(pr); r != nil {
		return r
	}
	if p.row.PullRequestURL == nil || *p.row.PullRequestURL != pr.HTMLURL {
		if p.row, err = p.s.cfg.RunRepo.SetRunPullRequestURL(ctx, p.row.ID, pr.HTMLURL); err != nil {
			return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", "the pull request is open, and the run could not be linked to it", err)
		}
	}
	unattributed := p.unattributed
	if unattributed == nil {
		unattributed = []string{}
	}
	created := p.resp.Created
	p.resp = publishPullRequestResponse{RunID: p.row.ID.String(), PublicationSequence: p.sequence, PRNumber: pr.Number, PRURL: pr.HTMLURL,
		Branch: p.req.Branch, BaseRef: p.req.BaseRef, HeadSHA: p.req.HeadSHA, Created: created,
		VouchedCommits: p.req.Commits, UnattributedCommits: unattributed}
	return nil
}

// recordOpened writes the pull request artifact and its pull_request_opened
// row once per pull request, as a runner's upload does. A repeated call finds an
// artifact whose row is missing by its pull request number and head.
func (p *publication) recordOpened(ctx context.Context, pr *githubclient.HeadPullRequest) *publicationRefusal {
	failed := func(err error) *publicationRefusal {
		return publicationRetry(http.StatusInternalServerError, "publication_unrecorded", "the pull request is open, and its record could not be written", err)
	}
	rows, err := p.s.cfg.AuditRepo.ListForRunByCategory(ctx, p.row.ID, "pull_request_opened")
	if err != nil {
		return failed(err)
	}
	for _, e := range rows {
		var o struct {
			PRNumber int `json:"pr_number"`
		}
		if json.Unmarshal(e.Payload, &o) == nil && o.PRNumber == pr.Number {
			return nil
		}
	}
	content, err := json.Marshal(pullRequestBody{PRNumber: pr.Number, PRURL: pr.HTMLURL, Branch: p.req.Branch, HeadSHA: p.req.HeadSHA,
		BaseSHA: p.compare.MergeBaseSHA, Title: pr.Title, FilesChangedCount: p.compare.FilesChanged})
	if err != nil {
		return failed(err)
	}
	stored, err := p.s.cfg.ArtifactRepo.ListForStage(ctx, p.stage.ID)
	if err != nil {
		return failed(err)
	}
	var art *artifact.Artifact
	for _, a := range stored {
		var b pullRequestBody
		if a.Kind == artifact.KindPullRequest && json.Unmarshal(a.Content, &b) == nil && b.PRNumber == pr.Number && b.HeadSHA == p.req.HeadSHA {
			art, content = a, a.Content
		}
	}
	if art == nil {
		art, err = p.s.cfg.ArtifactRepo.Create(ctx, artifact.CreateParams{StageID: p.stage.ID, Kind: artifact.KindPullRequest,
			Content: content, ContentHash: sha256Hex(content)})
		if err != nil {
			return failed(err)
		}
	}
	if _, err := p.append(ctx, "pull_request_opened", &p.stage.ID, map[string]any{
		"run_id": p.row.ID.String(), "stage_id": p.stage.ID.String(), "artifact_id": art.ID.String(), "content_hash": art.ContentHash,
		"pr_number": pr.Number, "pr_url": pr.HTMLURL, "branch": p.req.Branch, "head_sha": p.req.HeadSHA, "base_sha": p.compare.MergeBaseSHA,
		"files_changed_count": p.compare.FilesChanged, "size_bytes": len(content), "auth_method": approvalCredentialKind(p.id),
		vouchPublicationSequenceField: p.sequence,
	}); err != nil {
		return failed(err)
	}
	return nil
}

// finish opens the review gate and refreshes what others see. It runs after
// the lock, because the stage advance may take locks of its own.
func (p *publication) finish(ctx context.Context) *publicationRefusal {
	s := p.s
	// The review step writes the run's link again.
	row, err := s.cfg.RunRepo.GetRun(ctx, p.row.ID)
	if err != nil {
		return publicationRetry(http.StatusInternalServerError, "internal_error", "the pull request is open and linked, and the run could not be read", err)
	}
	p.row = row
	if r := p.checkLink(&githubclient.HeadPullRequest{HTMLURL: p.resp.PRURL}); r != nil {
		return r
	}
	if !s.verifyBranchLineage(ctx, p.row.ID, p.stage, p.req.HeadSHA, p.resp.PRNumber) {
		return refusePublication("publication_foreign_commit", "a commit nobody declared reached the branch after the declaration, so the run failed; start a new run", nil)
	}
	if err := s.initializeHumanReviewAfterPR(ctx, p.row.ID, p.stage, p.resp.PRURL); err != nil && !p.reviewOpen(ctx) {
		return publicationRetry(http.StatusInternalServerError, "review_initialization_failed", "the pull request is open and linked, and its review could not be opened", err)
	}
	if s.auditCheckPublisher != nil {
		if _, err := s.recomputeAndPublishAuditCompleteAtHead(ctx, p.row.ID, p.req.HeadSHA); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "publish-pull-request: the audit check could not be posted; a repeated call posts it",
				slog.String("run_id", p.row.ID.String()), slog.String("error", sanitizeForgeReadDetail("", err.Error())))
		}
	}
	if p.opens {
		s.notifyStatusUpdate(ctx, p.row.ID, lifecyclePROpened)
		s.notifyBoardTransition(ctx, p.row.ID, lifecyclePROpened)
	}
	return nil
}

// reviewOpen reports whether a simultaneous call opened the review gate first.
func (p *publication) reviewOpen(ctx context.Context) bool {
	stage, err := p.s.cfg.RunRepo.GetStage(ctx, p.stage.ID)
	return err == nil && stage.State == run.StageStateAwaitingApproval
}
