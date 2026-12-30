package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const (
	pubC1     = "1111111111111111111111111111111111111111"
	pubHead   = "2222222222222222222222222222222222222222"
	pubNext   = "3333333333333333333333333333333333333333"
	pubFork   = "4444444444444444444444444444444444444444"
	pubBranch = "42-my-change"
	pubApp    = "fishhawk-dev"
)

// ophForge is the part of the fake GitHub only publication talks to: GET /app,
// GET /pulls and POST /pulls.
type ophForge struct {
	// authors and bodies describe the pull requests of mcqGitHub.prs.
	authors map[int]map[string]any
	bodies  map[int]string
	auto    map[int]bool
	creates []map[string]string
	// createStatus answers POST /pulls instead of creating; createThenFail
	// creates and then answers 502 as a lost response does.
	createStatus   int
	createBody     string
	createThenFail bool
	// createFailStatus replaces 501 as that failure.
	createFailStatus int
	// listEmpty hides every pull request from the list.
	listEmpty bool
	// longDuplicate pads the duplicate answer so the client cannot read it.
	longDuplicate bool
	// onCreate runs before the pull request exists, outside the lock.
	onCreate  func()
	appStatus int
	// lateHead is the head a new pull request shows instead of the branch's.
	lateHead string
	listFail bool
	// account answers GET /users/{login}, alice with number 10 when nil.
	account     map[string]any
	accountGone bool
}

func (g *mcqGitHub) publicationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /users/{login}", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		account := g.pub.account
		if g.pub.accountGone {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if account == nil {
			account = ghAccount("User", "alice", 10)
		}
		_ = json.NewEncoder(w).Encode(account)
	})
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.pub.appStatus != 0 {
			w.WriteHeader(g.pub.appStatus)
			return
		}
		_, _ = fmt.Fprintf(w, `{"slug":%q}`, pubApp)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.pub.listFail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, branch, _ := strings.Cut(r.URL.Query().Get("head"), ":")
		out := []map[string]any{}
		for n, pr := range g.prs {
			if g.pub.listEmpty || pr.branch != branch || (r.URL.Query().Get("state") != "all" && pr.state != "open") {
				continue
			}
			base := pr.base
			if base == "" {
				base = mcqBase
			}
			one := map[string]any{"number": n, "html_url": fmt.Sprintf("https://github.com/x/y/pull/%d", n), "title": "t",
				"body": g.pub.bodies[n], "state": pr.state, "user": g.pub.authors[n], "base": map[string]any{"ref": base},
				"head": map[string]any{"ref": pr.branch, "sha": pr.head, "repo": map[string]any{"full_name": pr.headRepo}}}
			if g.pub.auto[n] {
				one["auto_merge"] = map[string]any{"merge_method": "squash"}
			}
			out = append(out, one)
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		hook := g.pub.onCreate
		g.mu.Unlock()
		if hook != nil {
			hook()
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.pub.creates = append(g.pub.creates, in)
		if g.pub.createStatus != 0 {
			w.WriteHeader(g.pub.createStatus)
			_, _ = w.Write([]byte(g.pub.createBody))
			return
		}
		for _, pr := range g.prs {
			if pr.branch == in["head"] && pr.state == "open" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				if g.pub.longDuplicate {
					_, _ = w.Write([]byte(`{"message":"` + strings.Repeat("x", 300) + `"}`))
				}
				_, _ = w.Write([]byte(`{"errors":[{"message":"A pull request already exists for x:b."}]}`))
				return
			}
		}
		n := 900 + len(g.pub.creates)
		head := g.baseTip[in["head"]]
		if g.pub.lateHead != "" {
			head = g.pub.lateHead
		}
		g.prs[n] = &mcqPR{head: head, branch: in["head"], state: "open", base: in["base"], headRepo: "x/y"}
		g.pub.authors[n], g.pub.bodies[n] = ghAccount("Bot", pubApp+"[bot]", 77), in["body"]
		if g.pub.createThenFail {
			// 501 is not retried by the client, so the test sees one attempt.
			w.WriteHeader(max(g.pub.createFailStatus, http.StatusNotImplemented))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"node_id":"PR","number":%d,"html_url":"https://github.com/x/y/pull/%d","state":"open","head":{"sha":%q}}`, n, n, head)
	})
}

func ghAccount(kind, login string, id int64) map[string]any {
	return map[string]any{"type": kind, "login": login, "id": id}
}

// pubFixture is one unpublished publication-shaped run whose branch holds
// pubC1 and pubHead, both attributed to alice.
type pubFixture struct {
	*ophFixture
	id uuid.UUID
}

func newPub(t *testing.T, doc string) *pubFixture {
	t.Helper()
	f := newMCQFixture(t)
	f.srv.cfg.ArtifactRepo = artifact.NewPostgresRepository(f.pool)
	f.srv.cfg.DefaultBranch = defaultbranch.Static(mcqBase)
	f.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: f.repo}
	f.gh.set(func() {
		f.gh.pub.authors, f.gh.pub.bodies, f.gh.pub.auto = map[int]map[string]any{}, map[int]string{}, map[int]bool{}
	})
	p := &pubFixture{ophFixture: &ophFixture{mcqFixture: f}}
	p.id = p.newRun(t, doc)
	p.setBranch(pubHead)
	p.compare(pubHead, 2, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10))
	return p
}

func (p *pubFixture) newRun(t *testing.T, doc string) uuid.UUID {
	t.Helper()
	inst := int64(99)
	row, err := p.repo.CreateRun(context.Background(), run.CreateRunParams{Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: run.TriggerCLI, InstallationID: &inst, WorkflowSpec: []byte(doc)})
	if err != nil {
		t.Fatal(err)
	}
	p.exec(`UPDATE runs SET state = 'running' WHERE id = $1`, row.ID)
	if _, err := p.repo.CreateStage(context.Background(), run.CreateStageParams{RunID: row.ID, Sequence: 0, Type: run.StageTypeReview,
		ExecutorKind: run.ExecutorHuman, ExecutorRef: "human"}); err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func pubCommit(sha, kind, login string, id int64) string {
	if kind == "" {
		return fmt.Sprintf(`{"sha":%q,"author":null}`, sha)
	}
	return fmt.Sprintf(`{"sha":%q,"author":{"type":%q,"login":%q,"id":%d}}`, sha, kind, login, id)
}

func (p *pubFixture) compare(head string, total int, commits ...string) {
	p.gh.set(func() {
		if p.gh.compareBody == nil {
			p.gh.compareBody = map[string]string{}
		}
		p.gh.compareBody[mcqBase+"..."+head] = fmt.Sprintf(`{"total_commits":%d,"merge_base_commit":{"sha":%q},"commits":[%s],"files":[{},{}]}`,
			total, pubFork, strings.Join(commits, ","))
	})
}

// setBranch moves the branch, and its open pull request with it.
func (p *pubFixture) setBranch(sha string) {
	p.gh.set(func() {
		p.gh.baseTip[pubBranch] = sha
		for _, pr := range p.gh.prs {
			if pr.branch == pubBranch && pr.state == "open" {
				pr.head = sha
			}
		}
	})
}

func pubAlice() Identity {
	return Identity{Subject: "github:alice", TokenID: "tok", AuthMethod: "oauth", Scopes: []string{"write:stages"},
		forgeProvider: "github", forgeHost: "github.com", forgeUserID: 10}
}

func pubRequest() publishPullRequestRequest {
	return publishPullRequestRequest{Branch: pubBranch, BaseRef: mcqBase, HeadSHA: pubHead, Commits: []string{pubC1, pubHead},
		Reason: "my own change", Title: "fix: my change", Body: "Refs #42"}
}

func (p *pubFixture) publishRaw(id Identity, run uuid.UUID, raw string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+run.String()+"/publish-pull-request", strings.NewReader(raw))
	req.SetPathValue("run_id", run.String())
	w := httptest.NewRecorder()
	p.srv.handlePublishPullRequest(w, withIdentity(req, id))
	return w
}

func (p *pubFixture) publish(body publishPullRequestRequest) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	return p.publishRaw(pubAlice(), p.id, string(raw))
}

func (p *pubFixture) mustPublish(t *testing.T, body publishPullRequestRequest) publishPullRequestResponse {
	t.Helper()
	w := p.publish(body)
	var out publishPullRequestResponse
	if (w.Code != http.StatusOK && w.Code != http.StatusCreated) || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("publish = %d: %s", w.Code, w.Body.String())
	}
	if out.Created != (w.Code == http.StatusCreated) {
		t.Fatalf("created=%v with status %d", out.Created, w.Code)
	}
	return out
}

func pubRefused(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var env errorEnvelope
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || w.Code != status || env.Error.Code != code {
		t.Fatalf("publish = %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

func (p *pubFixture) creates() int {
	p.gh.mu.Lock()
	defer p.gh.mu.Unlock()
	return len(p.gh.pub.creates)
}

func (p *pubFixture) count(t *testing.T, category string) int {
	t.Helper()
	rows, err := p.audit.ListForRunByCategory(context.Background(), p.id, category)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func (p *pubFixture) prURL(t *testing.T) string {
	t.Helper()
	row, err := p.repo.GetRun(context.Background(), p.id)
	if err != nil {
		t.Fatal(err)
	}
	if row.PullRequestURL == nil {
		return ""
	}
	return *row.PullRequestURL
}

// rows asserts the whole record of p's run.
func (p *pubFixture) requireRecord(t *testing.T, started, vouched, settled, opened int) {
	t.Helper()
	got := []int{p.count(t, CategoryHumanLedPublicationStarted), p.count(t, CategoryOperatorCommitVouched),
		p.count(t, CategoryHumanLedPublicationSettled), p.count(t, "pull_request_opened")}
	if want := []int{started, vouched, settled, opened}; !slices.Equal(got, want) {
		t.Fatalf("started, vouched, settled, opened rows = %v, want %v", got, want)
	}
}

// TestPublishPullRequest_EndToEnd publishes, repeats, and merges through the
// hold: the rows written here are the ones the hold reads.
func TestPublishPullRequest_EndToEnd(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.compare(pubHead, 2, pubCommit(pubC1, "", "", 0), pubCommit(pubHead, "User", "Alice", 10))
	req := pubRequest()
	req.VerificationClaim = "I ran the tests"
	out := p.mustPublish(t, req)
	if !out.Created || out.HeadSHA != pubHead || !slices.Equal(out.UnattributedCommits, []string{pubC1}) || !slices.Equal(out.VouchedCommits, req.Commits) {
		t.Fatalf("response = %+v", out)
	}
	p.requireRecord(t, 1, 2, 1, 1)
	if got := p.prURL(t); got != out.PRURL {
		t.Fatalf("run link = %q, want %q", got, out.PRURL)
	}
	stages, _ := p.repo.ListStagesForRun(context.Background(), p.id)
	if stages[0].State != run.StageStateAwaitingApproval {
		t.Fatalf("review stage = %s, want awaiting_approval", stages[0].State)
	}
	sent := p.gh.pub.creates[0]
	if sent["head"] != pubBranch || sent["base"] != mcqBase || sent["title"] != req.Title ||
		!strings.HasPrefix(sent["body"], "Refs #42\n\n---\n") || !strings.Contains(sent["body"], "`alice`") {
		t.Fatalf("create = %v", sent)
	}
	r := &mcqRun{id: p.id, pr: out.PRNumber, prURL: out.PRURL, branch: pubBranch}
	started := ophLast(t, p.mcqFixture, r, CategoryHumanLedPublicationStarted)
	var rec map[string]any
	_ = json.Unmarshal(started.Payload, &rec)
	if rec["caller_verification_claim"] != "I ran the tests" || rec["credential_kind"] != "oauth" ||
		fmt.Sprint(rec["unattributed_commits"]) != "["+pubC1+"]" || *started.ActorSubject != "github:alice" {
		t.Fatalf("started row = %v", rec)
	}

	// The same call again changes nothing.
	if again := p.mustPublish(t, req); again.Created || again.PRNumber != out.PRNumber || again.PublicationSequence != out.PublicationSequence {
		t.Fatalf("repeat = %+v", again)
	}
	p.requireRecord(t, 1, 2, 1, 1)

	p.r = r
	p.snapshot(ophBot, "alice")
	d := faFold(t, p.mcqFixture, r, pubHead)
	if !d.approved() || !d.VoucherException {
		t.Fatalf("fold = %s/%s (%s), want the voucher's own approval admitted", d.Result, d.Reason, d.Detail)
	}

	// A new commit holds until it is declared and approved again.
	p.setBranch(pubNext)
	p.compare(pubNext, 3, pubCommit(pubC1, "", "", 0), pubCommit(pubHead, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10))
	p.snapshot(ophBot, "alice")
	if d := faFold(t, p.mcqFixture, r, pubNext); d.approved() || d.Reason != publicationReasonUndeclared {
		t.Fatalf("undeclared head: fold = %s/%s, want %s", d.Result, d.Reason, publicationReasonUndeclared)
	}
	pubRefused(t, p.publish(req), http.StatusConflict, "publication_head_mismatch")
	req.HeadSHA, req.Commits = pubNext, []string{pubC1, pubHead, pubNext}
	next := p.mustPublish(t, req)
	if next.Created || next.PRNumber != out.PRNumber || next.PublicationSequence == out.PublicationSequence || p.creates() != 1 {
		t.Fatalf("new head = %+v, creates %d", next, p.creates())
	}
	p.requireRecord(t, 2, 5, 2, 1)
	if d := faFold(t, p.mcqFixture, r, pubNext); !d.approved() {
		t.Fatalf("declared head: fold = %s/%s (%s), want approved", d.Result, d.Reason, d.Detail)
	}
}

// TestPublishPullRequest_TwoMembers: with a second listed member the
// publisher's own approval does not qualify and the other member's does.
func TestPublishPullRequest_TwoMembers(t *testing.T) {
	p := newPub(t, ophSpec(ophBoth, ""))
	out := p.mustPublish(t, pubRequest())
	p.r = &mcqRun{id: p.id, pr: out.PRNumber, prURL: out.PRURL, branch: pubBranch}
	p.snapshot(ophBot, "alice")
	if d := faFold(t, p.mcqFixture, p.r, pubHead); d.approved() {
		t.Fatal("the publisher approved their own change beside a second member")
	}
	p.snapshot(ophBot, "bob")
	if d := faFold(t, p.mcqFixture, p.r, pubHead); !d.approved() || d.VoucherException {
		t.Fatalf("bob: fold = %s/%s (%s), want a plain approval", d.Result, d.Reason, d.Detail)
	}
}

// TestPublishPullRequest_Caller covers ADR-180 point 2. No refusal writes a row.
func TestPublishPullRequest_Caller(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	scopes := []string{"write:stages"}
	raw, _ := json.Marshal(pubRequest())
	for _, tc := range []struct {
		name   string
		id     Identity
		status int
		code   string
	}{
		{"anonymous", Identity{Subject: "anonymous"}, http.StatusUnauthorized, "authentication_required"},
		{"static token", Identity{Subject: "github:alice", TokenID: "t", AuthMethod: "static", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"unrecorded token", Identity{Subject: "github:alice", TokenID: "t", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"unknown kind", Identity{Subject: "github:alice", TokenID: "t", AuthMethod: "new", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"session", Identity{Subject: "github:alice", SessionID: "s", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"run-bound", Identity{Subject: "mcp:run:" + p.id.String(), TokenID: "t", Scopes: scopes}, http.StatusForbidden, "agent_token_forbidden"},
		{"operator agent", Identity{Subject: "operator-agent/driver", TokenID: "t", AuthMethod: "oauth", Scopes: scopes}, http.StatusForbidden, "agent_token_forbidden"},
		{"bot login", Identity{Subject: "github:helper[bot]", TokenID: "t", AuthMethod: "oauth", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"no forge", Identity{Subject: "alice", TokenID: "t", AuthMethod: "oauth", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"other forge", Identity{Subject: "gitlab:alice", TokenID: "t", AuthMethod: "oauth", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
		{"other host", Identity{Subject: "github:alice", TokenID: "t", AuthMethod: "oauth", Scopes: scopes, forgeProvider: "github", forgeHost: "ghe.example", forgeUserID: 10}, http.StatusForbidden, "forge_identity_required"},
		{"no scope", Identity{Subject: "github:alice", TokenID: "t", AuthMethod: "oauth", Scopes: []string{"write:runs"}, forgeProvider: "github", forgeHost: "github.com", forgeUserID: 10}, http.StatusForbidden, "insufficient_scope"},
		{"no account number", Identity{Subject: "github:alice", TokenID: "t", AuthMethod: "oauth", Scopes: scopes, forgeProvider: "github"}, http.StatusForbidden, "forge_identity_required"},
		{"OAuth server token", Identity{Subject: "github:alice", TokenID: "t", OAuthAudience: "https://fishhawk.example", Scopes: scopes}, http.StatusForbidden, "forge_identity_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pubRefused(t, p.publishRaw(tc.id, p.id, string(raw)), tc.status, tc.code)
		})
	}
	p.requireRecord(t, 0, 0, 0, 0)
	// GitHub now gives the login to another account, or spells it differently.
	for name, account := range map[string]map[string]any{
		"reassigned": ghAccount("User", "alice", 11), "respelled": ghAccount("User", "Alice", 10), "gone": nil, "an app": ghAccount("Bot", "alice", 10),
	} {
		p.gh.set(func() { p.gh.pub.account, p.gh.pub.accountGone = account, account == nil })
		w := p.publish(pubRequest())
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "forge_identity_required") {
			t.Fatalf("%s = %d: %s", name, w.Code, w.Body.String())
		}
	}
	p.requireRecord(t, 0, 0, 0, 0)
}

func TestPublishPullRequest_InvalidRequest(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	for name, change := range map[string]func(*publishPullRequestRequest){
		"branch missing":      func(r *publishPullRequestRequest) { r.Branch = "" },
		"branch is a ref":     func(r *publishPullRequestRequest) { r.Branch = "refs/heads/x" },
		"branch of a run":     func(r *publishPullRequestRequest) { r.Branch = "fishhawk/run-1" },
		"branch is the base":  func(r *publishPullRequestRequest) { r.Branch = mcqBase },
		"base missing":        func(r *publishPullRequestRequest) { r.BaseRef = "" },
		"short head":          func(r *publishPullRequestRequest) { r.HeadSHA = pubHead[:12] },
		"no commits":          func(r *publishPullRequestRequest) { r.Commits = nil },
		"short commit":        func(r *publishPullRequestRequest) { r.Commits[0] = pubC1[:12] },
		"repeated commit":     func(r *publishPullRequestRequest) { r.Commits[0] = pubHead },
		"head not listed":     func(r *publishPullRequestRequest) { r.Commits = []string{pubC1} },
		"reason missing":      func(r *publishPullRequestRequest) { r.Reason = " " },
		"claim too long":      func(r *publishPullRequestRequest) { r.VerificationClaim = strings.Repeat("a", 5000) },
		"title missing":       func(r *publishPullRequestRequest) { r.Title = "" },
		"title of two lines":  func(r *publishPullRequestRequest) { r.Title = "a\nb" },
		"body with a marker":  func(r *publishPullRequestRequest) { r.Body = "<!-- " + publicationMarkerName + " run=x -->" },
		"too many commits":    func(r *publishPullRequestRequest) { r.Commits = make([]string, 251) },
		"body over the limit": func(r *publishPullRequestRequest) { r.Body = strings.Repeat("a", 60001) },
	} {
		t.Run(name, func(t *testing.T) {
			req := pubRequest()
			change(&req)
			pubRefused(t, p.publish(req), http.StatusBadRequest, "validation_failed")
		})
	}
	good, _ := json.Marshal(pubRequest())
	for _, raw := range []string{"", "{", `{"approve":true}`, string(good) + "{}"} {
		pubRefused(t, p.publishRaw(pubAlice(), p.id, raw), http.StatusBadRequest, "validation_failed")
	}
	pubRefused(t, p.publishRaw(pubAlice(), uuid.New(), string(good)), http.StatusNotFound, "run_not_found")
	bad := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(good)))
	w := httptest.NewRecorder()
	p.srv.handlePublishPullRequest(w, withIdentity(bad, pubAlice()))
	pubRefused(t, w, http.StatusBadRequest, "validation_failed")
	p.srv.cfg.MergeQueue = nil
	pubRefused(t, p.publish(pubRequest()), http.StatusServiceUnavailable, "publication_unconfigured")
	p.requireRecord(t, 0, 0, 0, 0)
}

// TestPublishPullRequest_Refused covers every refusal of points 1, 3 and 7 that
// needs the run or the forge. None writes a row or creates a pull request.
func TestPublishPullRequest_Refused(t *testing.T) {
	existing := func(kind, login, body string) func(*pubFixture) {
		return func(p *pubFixture) {
			p.gh.set(func() {
				p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", headRepo: "x/y"}
				p.gh.pub.authors[5], p.gh.pub.bodies[5] = ghAccount(kind, login, 5), body
			})
		}
	}
	shape := func(old, new string) string { return strings.Replace(ophSpec(ophAlice, ""), old, new, 1) }
	for _, tc := range []struct {
		name   string
		doc    string
		setup  func(*pubFixture)
		status int
		code   string
	}{
		{name: "count two", doc: shape("count: 1", "count: 2"), code: "publication_unsupported"},
		{name: "no members", doc: shape("              members: ["+ophAlice+"]\n", ""), code: "publication_unsupported"},
		{name: "author may approve", doc: shape("not: [author, agent]", "not: [agent]"), code: "publication_unsupported"},
		{name: "agent may approve", doc: shape("not: [author, agent]", "not: [author]"), code: "publication_unsupported"},
		{name: "no pull request input", doc: shape("        inputs:\n          - source: pull_request\n            required: true\n", ""), code: "publication_unsupported"},
		{name: "second gate", doc: ophSpec(ophAlice, "") + "          - type: approval\n            approvals:\n              count: 1\n", code: "publication_unsupported"},
		{name: "optional pull request", doc: shape("required: true", "required: false"), code: "publication_unsupported"},
		{name: "agent stage", doc: mcvUndelegatedSpecYAML, code: "publication_unsupported"},
		{name: "unreadable workflow", doc: "version: [", code: "publication_unsupported"},
		{name: "run is over", setup: func(p *pubFixture) { p.exec(`UPDATE runs SET state = 'cancelled' WHERE id = $1`, p.id) }, code: "publication_unsupported"},
		{name: "review is over", setup: func(p *pubFixture) { p.exec(`UPDATE stages SET state = 'succeeded' WHERE run_id = $1`, p.id) }, code: "publication_unsupported"},
		{name: "no installation", setup: func(p *pubFixture) { p.exec(`UPDATE runs SET installation_id = NULL WHERE id = $1`, p.id) }, code: "publication_unsupported"},
		{name: "another base", setup: func(p *pubFixture) { p.srv.cfg.DefaultBranch = defaultbranch.Static("trunk") }, code: "publication_base_unsupported"},
		{name: "default branch unreadable", setup: func(p *pubFixture) { p.srv.cfg.DefaultBranch = defaultbranch.Static("") }, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "app unreadable", setup: func(p *pubFixture) { p.gh.set(func() { p.gh.pub.appStatus = 401 }) }, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "head moved", setup: func(p *pubFixture) { p.setBranch(pubNext) }, code: "publication_head_mismatch"},
		{name: "branch missing", setup: func(p *pubFixture) { p.gh.set(func() { p.gh.baseTipStatus[pubBranch] = 404 }) }, code: "publication_branch_not_found"},
		{name: "branch unreadable", setup: func(p *pubFixture) { p.gh.set(func() { p.gh.baseTipStatus[pubBranch] = 403 }) }, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "undeclared commit", setup: func(p *pubFixture) {
			p.compare(pubHead, 3, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10))
		}, code: "publication_commits_mismatch"},
		{name: "declared commit absent", setup: func(p *pubFixture) { p.compare(pubHead, 1, pubCommit(pubHead, "User", "alice", 10)) }, code: "publication_commits_mismatch"},
		{name: "truncated list", setup: func(p *pubFixture) {
			p.compare(pubHead, 300, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10))
		}, code: "publication_commits_incomplete"},
		{name: "commits unreadable", setup: func(p *pubFixture) {
			p.gh.set(func() { p.gh.compareBody[mcqBase+"..."+pubHead] = "not json" })
		}, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "no merge base", setup: func(p *pubFixture) {
			p.gh.set(func() {
				p.gh.compareBody[mcqBase+"..."+pubHead] = `{"total_commits":2,"commits":[{"sha":"` + pubC1 + `","author":null},{"sha":"` + pubHead + `","author":null}]}`
			})
		}, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "commit of another person", setup: func(p *pubFixture) {
			p.compare(pubHead, 2, pubCommit(pubC1, "User", "bob", 11), pubCommit(pubHead, "User", "alice", 10))
		}, code: "publication_commit_not_yours"},
		{name: "commit of a bot", setup: func(p *pubFixture) {
			p.compare(pubHead, 2, pubCommit(pubC1, "Bot", "alice", 10), pubCommit(pubHead, "User", "alice", 10))
		}, code: "publication_commit_not_yours"},
		{name: "commit of an account without a login", setup: func(p *pubFixture) {
			p.compare(pubHead, 2, pubCommit(pubC1, "User", "", 11), pubCommit(pubHead, "User", "alice", 10))
		}, code: "publication_commits_incomplete"},
		{name: "opened by a person", setup: existing("User", "alice", ""), code: "publication_pull_request_foreign"},
		{name: "opened by the app for another run", setup: existing("Bot", pubApp+"[bot]", "<!-- fishhawk-publication run="+uuid.NewString()+" -->"), code: "publication_pull_request_foreign"},
		{name: "pull requests unreadable", setup: func(p *pubFixture) { p.gh.set(func() { p.gh.pub.listFail = true }) }, status: http.StatusBadGateway, code: "publication_forge_error"},
		{name: "run linked elsewhere", setup: func(p *pubFixture) {
			_, _ = p.repo.SetRunPullRequestURL(context.Background(), p.id, "https://github.com/x/y/pull/3")
		}, code: "publication_pull_request_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, status := tc.doc, tc.status
			if doc == "" {
				doc = ophSpec(ophAlice, "")
			}
			if status == 0 {
				status = http.StatusConflict
			}
			p := newPub(t, doc)
			if tc.setup != nil {
				tc.setup(p)
			}
			pubRefused(t, p.publish(pubRequest()), status, tc.code)
			p.requireRecord(t, 0, 0, 0, 0)
			if p.creates() != 0 {
				t.Fatal("a pull request was requested")
			}
		})
	}
	// A forged marker does not make a foreign pull request this run's own.
	p := newPub(t, ophSpec(ophAlice, ""))
	existing("Bot", pubApp+"[bot]", "<!-- fishhawk-publication run="+p.id.String()+" -->")(p)
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_foreign")

	// A numeric account id decides over the login.
	p = newPub(t, ophSpec(ophAlice, ""))
	id := pubAlice()
	id.forgeUserID = 12
	raw, _ := json.Marshal(pubRequest())
	pubRefused(t, p.publishRaw(id, p.id, string(raw)), http.StatusForbidden, "forge_identity_required")
	p.gh.set(func() { p.gh.pub.account = ghAccount("User", "alice", 12) })
	pubRefused(t, p.publishRaw(id, p.id, string(raw)), http.StatusConflict, "publication_commit_not_yours")

	// A closed pull request of someone else does not block the branch.
	p = newPub(t, ophSpec(ophAlice, ""))
	existing("User", "bob", "")(p)
	p.gh.set(func() { p.gh.prs[5].state = "closed" })
	p.mustPublish(t, pubRequest())
}

// TestPublishPullRequest_PublishedThenChanged: a published pull request that
// somebody closed, retargeted or armed is refused, and stays as it is.
func TestPublishPullRequest_PublishedThenChanged(t *testing.T) {
	for _, tc := range []struct {
		code   string
		change func(p *pubFixture, n int)
	}{
		{"publication_pull_request_closed", func(p *pubFixture, n int) { p.gh.prs[n].state = "closed" }},
		{"publication_base_changed", func(p *pubFixture, n int) { p.gh.prs[n].base = "release" }},
		{"publication_auto_merge_enabled", func(p *pubFixture, n int) { p.gh.pub.auto[n] = true }},
		{"publication_pull_request_foreign", func(p *pubFixture, n int) {
			p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", base: "release", headRepo: "x/y"}
			p.gh.pub.authors[5] = ghAccount("User", "bob", 11)
		}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			p := newPub(t, ophSpec(ophAlice, ""))
			out := p.mustPublish(t, pubRequest())
			p.gh.set(func() { tc.change(p, out.PRNumber) })
			pubRefused(t, p.publish(pubRequest()), http.StatusConflict, tc.code)
			p.requireRecord(t, 1, 2, 1, 1)
		})
	}
	// An edited description does not lose the pull request: its number is recorded.
	p := newPub(t, ophSpec(ophAlice, ""))
	out := p.mustPublish(t, pubRequest())
	p.gh.set(func() { p.gh.pub.bodies[out.PRNumber] = "edited" })
	if again := p.mustPublish(t, pubRequest()); again.PRNumber != out.PRNumber || p.creates() != 1 {
		t.Fatalf("repeat after an edit = %+v", again)
	}
	// One run publishes one branch.
	other := pubRequest()
	other.Branch = "43-other"
	p.gh.set(func() { p.gh.baseTip["43-other"] = pubHead })
	pubRefused(t, p.publish(other), http.StatusConflict, "publication_branch_mismatch")
}

// pubStopAudit fails the append numbered stop (from 1) of category.
type pubStopAudit struct {
	audit.Repository
	category string
	stop     int
	seen     int
}

func (a *pubStopAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == a.category {
		if a.seen++; a.seen == a.stop {
			return nil, errors.New("audit down")
		}
	}
	return a.Repository.AppendChained(ctx, p)
}

// pubStopRuns fails SetRunPullRequestURL.
type pubStopRuns struct{ run.Repository }

func (pubStopRuns) SetRunPullRequestURL(context.Context, uuid.UUID, string) (*run.Run, error) {
	return nil, errors.New("runs down")
}

// TestPublishPullRequest_StopAndRepeat stops the call after each step of
// ADR-180 point 4. The second call completes it with one pull request and no
// doubled row.
func TestPublishPullRequest_StopAndRepeat(t *testing.T) {
	stopAppend := func(category string, n int) func(*pubFixture) func() {
		return func(p *pubFixture) func() {
			p.srv.cfg.AuditRepo = &pubStopAudit{Repository: p.audit, category: category, stop: n}
			return func() { p.srv.cfg.AuditRepo = p.audit }
		}
	}
	for _, tc := range []struct {
		name    string
		stop    func(p *pubFixture) (repair func())
		creates int // after the stopped call
		record  [4]int
	}{
		{"started row", stopAppend(CategoryHumanLedPublicationStarted, 1), 0, [4]int{0, 0, 0, 0}},
		{"first vouch", stopAppend(CategoryOperatorCommitVouched, 1), 0, [4]int{1, 0, 0, 0}},
		{"second vouch", stopAppend(CategoryOperatorCommitVouched, 2), 0, [4]int{1, 1, 0, 0}},
		{"request row", stopAppend(CategoryHumanLedPublicationRequested, 1), 0, [4]int{1, 2, 0, 0}},
		{"create answer lost", func(p *pubFixture) func() {
			p.gh.set(func() { p.gh.pub.createThenFail = true })
			return func() { p.gh.set(func() { p.gh.pub.createThenFail = false }) }
		}, 1, [4]int{1, 2, 0, 0}},
		{"settled row", stopAppend(CategoryHumanLedPublicationSettled, 1), 1, [4]int{1, 2, 0, 0}},
		{"head not confirmed", func(p *pubFixture) func() {
			p.gh.set(func() { p.gh.prStatus = http.StatusForbidden })
			return func() { p.gh.set(func() { p.gh.prStatus = 0 }) }
		}, 1, [4]int{1, 2, 1, 0}},
		{"opened row", stopAppend("pull_request_opened", 1), 1, [4]int{1, 2, 1, 0}},
		{"run link", func(p *pubFixture) func() {
			p.srv.cfg.RunRepo = pubStopRuns{p.repo}
			return func() { p.srv.cfg.RunRepo = p.repo }
		}, 1, [4]int{1, 2, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPub(t, ophSpec(ophAlice, ""))
			repair := tc.stop(p)
			w := p.publish(pubRequest())
			if w.Code < 500 || !strings.Contains(w.Body.String(), `"retryable":true`) {
				t.Fatalf("stopped call = %d: %s", w.Code, w.Body.String())
			}
			p.requireRecord(t, tc.record[0], tc.record[1], tc.record[2], tc.record[3])
			if p.creates() != tc.creates || p.prURL(t) != "" {
				t.Fatalf("creates = %d, link = %q", p.creates(), p.prURL(t))
			}
			repair()
			out := p.mustPublish(t, pubRequest())
			p.requireRecord(t, 1, 2, 1, 1)
			if p.creates() != 1 || p.prURL(t) != out.PRURL {
				t.Fatalf("creates = %d, link = %q", p.creates(), p.prURL(t))
			}
			arts, err := p.srv.cfg.ArtifactRepo.ListForStage(context.Background(), mustStage(t, p))
			if err != nil || len(arts) != 1 {
				t.Fatalf("artifacts = %d (%v), want 1", len(arts), err)
			}
		})
	}
}

func mustStage(t *testing.T, p *pubFixture) uuid.UUID {
	t.Helper()
	stages, err := p.repo.ListStagesForRun(context.Background(), p.id)
	if err != nil || len(stages) != 1 {
		t.Fatalf("stages = %d (%v)", len(stages), err)
	}
	return stages[0].ID
}

func TestPublishPullRequest_Simultaneous(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	var wg sync.WaitGroup
	got := make([]*httptest.ResponseRecorder, 2)
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = p.publish(pubRequest()) }()
	}
	wg.Wait()
	codes := []int{got[0].Code, got[1].Code}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusOK, http.StatusCreated}) || p.creates() != 1 {
		t.Fatalf("codes = %v, creates = %d: %s / %s", codes, p.creates(), got[0].Body.String(), got[1].Body.String())
	}
	p.requireRecord(t, 1, 2, 1, 1)
}

// TestPublishPullRequest_HeadMovesDuringCreation: the pull request is recorded
// for this run and not linked. Declaring the new head completes it.
func TestPublishPullRequest_HeadMovesDuringCreation(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.pub.onCreate = func() { p.setBranch(pubNext) } })
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_head_mismatch")
	p.requireRecord(t, 1, 2, 1, 0)
	if p.prURL(t) != "" {
		t.Fatal("the run was linked to a head nobody declared")
	}
	p.compare(pubNext, 3, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10))
	req := pubRequest()
	req.HeadSHA, req.Commits = pubNext, []string{pubC1, pubHead, pubNext}
	if out := p.mustPublish(t, req); out.Created || p.creates() != 1 || p.prURL(t) != out.PRURL {
		t.Fatalf("second call = %+v", out)
	}
}

// TestPublishPullRequest_ForgeRefuses: a definite refusal settles the attempt,
// and the next call starts a new one, so the hold sees an open attempt again.
func TestPublishPullRequest_ForgeRefuses(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() {
		p.gh.pub.createStatus, p.gh.pub.createBody = 422, `{"message":"Validation Failed ghs_secretsecretsecretsecretsecretsecret"}`
	})
	w := p.publish(pubRequest())
	pubRefused(t, w, http.StatusConflict, "publication_forge_refused")
	if strings.Contains(w.Body.String(), "ghs_") {
		t.Fatalf("credential in the answer: %s", w.Body.String())
	}
	p.requireRecord(t, 1, 2, 1, 0)
	p.gh.set(func() { p.gh.pub.createStatus = 0 })
	p.mustPublish(t, pubRequest())
	p.requireRecord(t, 2, 4, 2, 1)

	// Someone else opens the branch's pull request in between.
	p = newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() {
		p.gh.pub.onCreate = func() {
			p.gh.set(func() {
				p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", headRepo: "x/y"}
				p.gh.pub.authors[5] = ghAccount("User", "bob", 11)
			})
		}
	})
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_foreign")
	if p.prURL(t) != "" {
		t.Fatal("a foreign pull request was linked")
	}
	// This request created nothing, so the attempt does not hold the branch.
	p.requireRecord(t, 1, 2, 1, 0)
}

// pubWire records every request the server sends to the forge.
type pubWire struct {
	mu    sync.Mutex
	calls []string
}

func (w *pubWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	w.calls = append(w.calls, r.Method+" "+r.URL.Path)
	w.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

// TestPublishPullRequest_NoCredentialAndNoOtherWrite: the fake app token is in
// no answer, audit row or log line (point 8), and the only request that writes
// to the forge is the one that opens the pull request (point 7).
func TestPublishPullRequest_NoCredentialAndNoOtherWrite(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	wire, logs := &pubWire{}, &syncBuffer{}
	p.srv.cfg.GitHub.HTTP = &http.Client{Transport: wire}
	p.srv.cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	out := p.publish(pubRequest()).Body.String()
	p.gh.set(func() { p.gh.prStatus = 403 })
	out += p.publish(pubRequest()).Body.String()
	rows, err := p.audit.ListForRun(context.Background(), p.id)
	if err != nil || len(rows) < 5 || logs.String() == "" {
		t.Fatalf("rows = %d (%v), logs %q", len(rows), err, logs.String())
	}
	out += logs.String()
	for _, e := range rows {
		out += string(e.Payload)
		if e.Category == CategoryMergeVerdictRecorded || strings.HasPrefix(e.Category, "merge_queue_") || strings.HasPrefix(e.Category, "approval") {
			t.Fatalf("publication wrote %s", e.Category)
		}
	}
	for _, secret := range []string{"ghs_t", "ghs_jwt"} {
		if strings.Contains(out, secret) {
			t.Fatalf("%s is in an output", secret)
		}
	}
	var writes []string
	for _, c := range wire.calls {
		if !strings.HasPrefix(c, "GET ") {
			writes = append(writes, c)
		}
	}
	if !slices.Equal(writes, []string{"POST /repos/x/y/pulls"}) {
		t.Fatalf("writes = %v", writes)
	}
}

// TestPublishPullRequest_CreateIsSentOnce uses the production client. The first
// request worked and its answer was lost. The next call finds that pull request,
// also when somebody edited or closed it, and never opens a second one.
func TestPublishPullRequest_CreateIsSentOnce(t *testing.T) {
	const otherMark = "<!-- " + publicationMarkerName + " broken -->"
	for _, tc := range []struct {
		name        string
		body, state string
		code        string
	}{
		{name: "untouched", state: "open"},
		{name: "mark removed", body: "edited", state: "open", code: "publication_pull_request_ambiguous"},
		{name: "mark removed and closed", body: "edited", state: "closed", code: "publication_pull_request_ambiguous"},
		{name: "mark damaged and closed", body: otherMark, state: "closed", code: "publication_pull_request_ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPub(t, ophSpec(ophAlice, ""))
			p.srv.cfg.GitHub.HTTP = githubclient.New(nil).HTTP
			// An older pull request of the app does not confuse the search.
			p.gh.set(func() {
				p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "closed", headRepo: "x/y"}
				p.gh.pub.authors[5] = ghAccount("Bot", pubApp+"[bot]", 77)
				p.gh.pub.createThenFail, p.gh.pub.createFailStatus = true, http.StatusBadGateway
			})
			pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
			p.requireRecord(t, 1, 2, 0, 0)
			p.gh.set(func() {
				p.gh.pub.createThenFail, p.gh.prs[901].state = false, tc.state
				if tc.body != "" {
					p.gh.pub.bodies[901] = tc.body
				}
			})
			if tc.code != "" {
				pubRefused(t, p.publish(pubRequest()), http.StatusConflict, tc.code)
				p.requireRecord(t, 1, 2, 0, 0)
			} else if out := p.mustPublish(t, pubRequest()); out.PRNumber != 901 {
				t.Fatalf("found %+v", out)
			}
			if p.creates() != 1 {
				t.Fatalf("creates = %d", p.creates())
			}
		})
	}
}

// TestPublishPullRequest_ListLags: the lost pull request is not listed yet. The
// run never asks GitHub a second time, says what to do, and finds it later.
func TestPublishPullRequest_ListLags(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.pub.createThenFail = true })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	// It is closed too, so GitHub would accept a second one.
	p.gh.set(func() {
		p.gh.pub.createThenFail, p.gh.pub.listEmpty, p.gh.prs[901].state = false, true, "closed"
	})
	for range 2 {
		w := p.publish(pubRequest())
		pubRefused(t, w, http.StatusServiceUnavailable, "publication_pending")
		for _, want := range []string{"cannot tell whether it was created", "It may still appear", "a new branch from a new run", `"retryable":true`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("answer lacks %q: %s", want, w.Body.String())
			}
		}
	}
	p.requireRecord(t, 1, 2, 0, 0)
	p.gh.set(func() { p.gh.pub.listEmpty, p.gh.prs[901].state = false, "open" })
	if out := p.mustPublish(t, pubRequest()); out.PRNumber != 901 || p.creates() != 1 {
		t.Fatalf("found %+v, creates %d", out, p.creates())
	}
	p.requireRecord(t, 1, 2, 1, 1)
}

// TestPublishPullRequest_DuplicateNotListed: GitHub refuses the request because
// of a pull request its list does not show yet. This run created nothing.
func TestPublishPullRequest_DuplicateNotListed(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		p := newPub(t, ophSpec(ophAlice, ""))
		p.gh.set(func() {
			p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", headRepo: "x/y"}
			p.gh.pub.authors[5] = ghAccount("User", "bob", 11)
			p.gh.pub.listEmpty, p.gh.pub.longDuplicate = true, unreadable
		})
		if unreadable {
			pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_forge_refused")
		} else {
			pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
		}
		p.requireRecord(t, 1, 2, 1, 0)
		p.gh.set(func() { p.gh.pub.listEmpty = false })
		pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_foreign")
	}
}

// TestPublishPullRequest_NewClaim: a repeated call records a new verification
// claim, and one without a claim changes nothing.
func TestPublishPullRequest_NewClaim(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	out := p.mustPublish(t, pubRequest())
	req := pubRequest()
	req.VerificationClaim = "I ran the tests"
	for range 2 {
		if again := p.mustPublish(t, req); again.PRNumber != out.PRNumber || again.Created {
			t.Fatalf("repeat = %+v", again)
		}
	}
	p.mustPublish(t, pubRequest())
	p.requireRecord(t, 2, 4, 2, 1)
	var rec map[string]any
	if err := json.Unmarshal(ophLast(t, p.mcqFixture, &mcqRun{id: p.id}, CategoryHumanLedPublicationStarted).Payload, &rec); err != nil ||
		rec["caller_verification_claim"] != "I ran the tests" {
		t.Fatalf("record = %v, %v", rec, err)
	}
}

// TestPublishPullRequest_AttributionChanged: a call stopped after its intent,
// and GitHub then attributes a commit to nobody. The record lists that commit.
func TestPublishPullRequest_AttributionChanged(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubStopAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, stop: 1}
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "publication_unrecorded")
	p.srv.cfg.AuditRepo = p.audit
	p.compare(pubHead, 2, pubCommit(pubC1, "", "", 0), pubCommit(pubHead, "User", "alice", 10))
	out := p.mustPublish(t, pubRequest())
	p.requireRecord(t, 2, 2, 2, 1)
	started := ophLast(t, p.mcqFixture, &mcqRun{id: p.id}, CategoryHumanLedPublicationStarted)
	var rec struct {
		Unattributed []string `json:"unattributed_commits"`
	}
	if err := json.Unmarshal(started.Payload, &rec); err != nil || !slices.Equal(rec.Unattributed, []string{pubC1}) ||
		!slices.Equal(out.UnattributedCommits, rec.Unattributed) || out.PublicationSequence != started.Sequence {
		t.Fatalf("record = %+v (%v), answer = %+v", rec, err, out)
	}
}

// TestPublishPullRequest_AutoMergeMeanwhile: somebody switches auto-merge on
// while the pull request is being published, so it is not linked.
func TestPublishPullRequest_AutoMergeMeanwhile(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubHookAudit{Repository: p.audit, category: CategoryHumanLedPublicationSettled, at: 1, hook: func() {
		p.gh.set(func() { p.gh.pub.auto[901] = true })
	}}
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_auto_merge_enabled")
	p.requireRecord(t, 1, 2, 1, 0)
	if p.prURL(t) != "" {
		t.Fatal("the run was linked")
	}
}

// TestPublishPullRequest_MarkerOfAnotherRun: two runs began to publish the
// branch, and one's pull request was edited to carry the other's mark.
func TestPublishPullRequest_MarkerOfAnotherRun(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	raw, _ := json.Marshal(pubRequest())
	second := p.newRun(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.pub.createStatus = http.StatusNotImplemented })
	pubRefused(t, p.publishRaw(pubAlice(), second, string(raw)), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.pub.createStatus = 0 })
	p.gh.set(func() { p.gh.pub.createThenFail = true })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.pub.createThenFail = false })
	// The pull request carries p's own mark, and the second run's request has no
	// known answer either.
	w := p.publish(pubRequest())
	pubRefused(t, w, http.StatusConflict, "publication_pull_request_ambiguous")
	if !strings.Contains(w.Body.String(), "another run published this branch") {
		t.Fatalf("refusal = %s", w.Body.String())
	}
	p.gh.set(func() {
		edited := strings.Replace(p.gh.pub.bodies[902], "run="+p.id.String(), "run="+second.String(), 1)
		if edited == p.gh.pub.bodies[902] {
			t.Error("the mark was not edited")
		}
		p.gh.pub.bodies[902] = edited
	})
	pubRefused(t, p.publishRaw(pubAlice(), second, string(raw)), http.StatusConflict, "publication_pull_request_ambiguous")
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_ambiguous")
	if p.creates() != 2 {
		t.Fatalf("creates = %d", p.creates())
	}
}

// TestPublishPullRequest_MarkerAfterPublication: a run whose own request
// got no answer does not take the pull request another run published, whatever
// its mark says.
func TestPublishPullRequest_MarkerAfterPublication(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	raw, _ := json.Marshal(pubRequest())
	stopped := p.newRun(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.pub.createStatus = http.StatusNotImplemented })
	pubRefused(t, p.publishRaw(pubAlice(), stopped, string(raw)), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.pub.createStatus = 0 })
	out := p.mustPublish(t, pubRequest())
	p.gh.set(func() {
		p.gh.pub.bodies[out.PRNumber] = strings.Replace(p.gh.pub.bodies[out.PRNumber], "run="+p.id.String(), "run="+stopped.String(), 1)
	})
	pubRefused(t, p.publishRaw(pubAlice(), stopped, string(raw)), http.StatusConflict, "publication_pull_request_ambiguous")

	// The mark is this run's own, and another run recorded the number.
	p = newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.pub.createThenFail = true })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.pub.createThenFail = false })
	own := p.id
	p.id = p.newRun(t, ophSpec(ophAlice, ""))
	seq := p.append(t, CategoryHumanLedPublicationStarted, map[string]any{"repo": "x/y", "branch": pubBranch, "base_ref": pubRequest().BaseRef})
	p.append(t, CategoryHumanLedPublicationSettled, map[string]any{"publication_sequence": seq, "pr_number": 901})
	p.id = own
	w := p.publish(pubRequest())
	pubRefused(t, w, http.StatusConflict, "publication_pull_request_ambiguous")
	if !strings.Contains(w.Body.String(), "another run published this branch") {
		t.Fatalf("refusal = %s", w.Body.String())
	}
}

// TestPublishPullRequest_RecordedButNotListed: the run recorded its pull
// request and stopped before the link. While GitHub's list omits it, nothing
// is created.
func TestPublishPullRequest_RecordedButNotListed(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.prStatus = http.StatusForbidden })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.prStatus, p.gh.pub.listEmpty, p.gh.prs[901].state = 0, true, "closed" })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	p.requireRecord(t, 1, 2, 1, 0)
	if p.creates() != 1 {
		t.Fatalf("creates = %d", p.creates())
	}
}

// TestPublishPullRequest_LockLapsedBeforeCreate: another call of the run wrote
// its request row first, so this call does not ask GitHub.
func TestPublishPullRequest_LockLapsedBeforeCreate(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubHookAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, at: 2, hook: func() {
		started := ophLast(t, p.mcqFixture, &mcqRun{id: p.id}, CategoryHumanLedPublicationStarted)
		payload, _ := json.Marshal(map[string]any{"publication_sequence": started.Sequence, "known_pull_requests": []int{}})
		if _, err := p.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: p.id, Timestamp: time.Now().UTC(),
			Category: CategoryHumanLedPublicationRequested, Payload: payload}); err != nil {
			t.Error(err)
		}
	}}
	pubRefused(t, p.publish(pubRequest()), http.StatusServiceUnavailable, "publication_pending")
	p.requireRecord(t, 1, 2, 0, 0)
	if p.creates() != 0 {
		t.Fatal("two calls asked for one attempt")
	}
}

// TestPublishPullRequest_NeverAsked: an attempt that stopped before its request
// cannot have opened the pull request that now carries its run's mark.
func TestPublishPullRequest_NeverAsked(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubStopAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, stop: 1}
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "publication_unrecorded")
	p.srv.cfg.AuditRepo = p.audit
	p.gh.set(func() {
		p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", headRepo: "x/y"}
		p.gh.pub.authors[5] = ghAccount("Bot", pubApp+"[bot]", 77)
		p.gh.pub.bodies[5] = "<!-- " + publicationMarkerName + " run=" + p.id.String() + " request=" + strings.Repeat("0", 32) + " -->"
	})
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_foreign")
}

// TestPublishPullRequest_RequestNeverSent: a call recorded its request and
// stopped. A pull request the app opened later for something else is not taken
// over, even with this run's mark and a made-up request value.
func TestPublishPullRequest_RequestNeverSent(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubReadAudit{Repository: p.audit, category: CategoryHumanLedPublicationRequested, failAt: 2}
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "publication_unrecorded")
	p.srv.cfg.AuditRepo = p.audit
	if n := p.count(t, CategoryHumanLedPublicationRequested); n != 1 || p.creates() != 0 {
		t.Fatalf("requests = %d, creates = %d", n, p.creates())
	}
	p.gh.set(func() {
		p.gh.prs[5] = &mcqPR{head: pubHead, branch: pubBranch, state: "open", headRepo: "x/y"}
		p.gh.pub.authors[5] = ghAccount("Bot", pubApp+"[bot]", 77)
	})
	for _, body := range []string{"", " request=" + strings.Repeat("0", 32)} {
		p.gh.set(func() {
			p.gh.pub.bodies[5] = "<!-- " + publicationMarkerName + " run=" + p.id.String() + body + " -->"
		})
		pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_ambiguous")
	}
	if p.prURL(t) != "" {
		t.Fatal("the run was linked to a pull request it did not open")
	}
}

// TestPublishPullRequest_VouchesHeadLast: readers take the newest vouch as the
// run's head, whatever order the caller declares.
func TestPublishPullRequest_VouchesHeadLast(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	req := pubRequest()
	slices.Reverse(req.Commits)
	p.mustPublish(t, req)
	r := &mcqRun{id: p.id}
	var v struct {
		SHA string `json:"vouched_sha"`
	}
	if err := json.Unmarshal(ophLast(t, p.mcqFixture, r, CategoryOperatorCommitVouched).Payload, &v); err != nil || v.SHA != pubHead {
		t.Fatalf("newest vouch = %q, %v", v.SHA, err)
	}

	// The branch gets a new head and then goes back to the first one.
	p.setBranch(pubNext)
	p.compare(pubNext, 3, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10))
	next := pubRequest()
	next.HeadSHA, next.Commits = pubNext, []string{pubC1, pubHead, pubNext}
	p.mustPublish(t, next)
	p.setBranch(pubHead)
	p.compare(pubHead, 2, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10))
	p.mustPublish(t, req)
	if head, err := recordedRunHead(context.Background(), p.audit, p.id); err != nil || head != pubHead {
		t.Fatalf("recorded head = %q, %v", head, err)
	}
}

// pubReadAudit runs hook once, right after a read of category, and fails the
// read numbered failAt (from 1).
type pubReadAudit struct {
	audit.Repository
	category string
	hook     func()
	failAt   int
}

func (a *pubReadAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	rows, err := a.Repository.ListForRunByCategory(ctx, id, category)
	if category == a.category && a.failAt > 0 {
		if a.failAt--; a.failAt == 0 {
			return nil, errors.New("read failed")
		}
	}
	if category == a.category && a.hook != nil {
		hook := a.hook
		a.hook = nil
		hook()
	}
	return rows, err
}

// append writes one row as another call of the run would.
func (p *pubFixture) append(t *testing.T, category string, payload map[string]any) int64 {
	t.Helper()
	raw, _ := json.Marshal(payload)
	e, err := p.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: p.id, Timestamp: time.Now().UTC(), Category: category, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	return e.Sequence
}

// TestPublishPullRequest_LockLapsedOtherBranch: another call of the run asked
// for another branch while this one read the records, so this one does not ask.
func TestPublishPullRequest_LockLapsedOtherBranch(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubReadAudit{Repository: p.audit, category: CategoryHumanLedPublicationStarted, hook: func() {
		seq := p.append(t, CategoryHumanLedPublicationStarted, map[string]any{"repo": "x/y", "branch": "43-other", "base_ref": pubRequest().BaseRef})
		p.append(t, CategoryHumanLedPublicationRequested, map[string]any{"publication_sequence": seq, "known_pull_requests": []int{}})
	}}
	pubRefused(t, p.publish(pubRequest()), http.StatusServiceUnavailable, "publication_pending")
	if p.creates() != 0 {
		t.Fatal("one run asked for two branches")
	}
}

// TestPublishPullRequest_LockLapsedHeadMoved: the branch moved, and another call
// asked for this attempt meanwhile, so it is not recorded as not created.
func TestPublishPullRequest_LockLapsedHeadMoved(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubHookAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, at: 2, hook: func() {
		started := ophLast(t, p.mcqFixture, &mcqRun{id: p.id}, CategoryHumanLedPublicationStarted)
		p.append(t, CategoryHumanLedPublicationRequested, map[string]any{"publication_sequence": started.Sequence, "known_pull_requests": []int{}})
		p.setBranch(pubNext)
	}}
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_head_mismatch")
	p.requireRecord(t, 1, 2, 0, 0)
}

// TestPublishPullRequest_BaseAfterFailure: a failed attempt still ties the run
// to its base, because its vouches still count for that base.
func TestPublishPullRequest_BaseAfterFailure(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	seq := p.append(t, CategoryHumanLedPublicationStarted, map[string]any{"repo": "x/y", "branch": pubBranch, "base_ref": "old-default"})
	p.append(t, CategoryHumanLedPublicationSettled, map[string]any{"publication_sequence": seq, "outcome": publicationOutcomeNotCreated})
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_branch_mismatch")
}

// TestPublishPullRequest_AccountCheckedAgain: the route's check lets a run it
// could not read pass, so the handler judges the run it read itself.
func TestPublishPullRequest_AccountCheckedAgain(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	row, err := p.repo.GetRun(context.Background(), p.id)
	if err != nil {
		t.Fatal(err)
	}
	row.AccountID = uuid.NewString()
	p.srv.cfg.RunRepo = &reviewInitFaultRepo{Repository: p.repo, readOverride: row}
	pubRefused(t, p.publish(pubRequest()), http.StatusForbidden, "account_forbidden")
	p.requireRecord(t, 0, 0, 0, 0)
}

// TestPublishPullRequest_LinkedDuringPublication: a link written while the call
// runs is not replaced.
func TestPublishPullRequest_LinkedDuringPublication(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	const other = "https://github.com/x/y/pull/3"
	p.srv.cfg.AuditRepo = &pubHookAudit{Repository: p.audit, category: "pull_request_opened", at: 1, hook: func() {
		if _, err := p.repo.SetRunPullRequestURL(context.Background(), p.id, other); err != nil {
			t.Error(err)
		}
	}}
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_mismatch")
	if p.prURL(t) != other {
		t.Fatalf("link = %q", p.prURL(t))
	}
}

// pubHookAudit runs hook after the append numbered at of category.
type pubHookAudit struct {
	audit.Repository
	category string
	at       int
	hook     func()
}

func (a *pubHookAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	e, err := a.Repository.AppendChained(ctx, p)
	if p.Category == a.category {
		if a.at--; a.at == 0 {
			a.hook()
		}
	}
	return e, err
}

// TestPublishPullRequest_AbandonedAttempt: a declaration the branch overtook
// before the forge was asked stays open, and so does one a stopped call left
// behind. Publishing the new head ends either.
func TestPublishPullRequest_AbandonedAttempt(t *testing.T) {
	next := pubRequest()
	next.HeadSHA, next.Commits = pubNext, []string{pubC1, pubHead, pubNext}
	list := []string{pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10)}

	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubHookAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, at: 2, hook: func() { p.setBranch(pubNext) }}
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_head_mismatch")
	p.requireRecord(t, 1, 2, 0, 0)
	if p.creates() != 0 {
		t.Fatal("the forge was asked for an outdated head")
	}
	p.srv.cfg.AuditRepo = p.audit
	p.compare(pubNext, 3, list...)
	p.mustPublish(t, next)
	p.requireRecord(t, 2, 5, 2, 1)

	p = newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubStopAudit{Repository: p.audit, category: CategoryOperatorCommitVouched, stop: 1}
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "publication_unrecorded")
	p.srv.cfg.AuditRepo = p.audit
	p.setBranch(pubNext)
	p.compare(pubNext, 3, list...)
	p.mustPublish(t, next)
	p.requireRecord(t, 2, 3, 2, 1)
}

// TestPublishPullRequest_LinkedElsewhereMeanwhile: a link the run got between
// two calls is not replaced.
func TestPublishPullRequest_LinkedElsewhereMeanwhile(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() { p.gh.prStatus = 403 })
	pubRefused(t, p.publish(pubRequest()), http.StatusBadGateway, "publication_forge_error")
	p.gh.set(func() { p.gh.prStatus = 0 })
	const other = "https://github.com/x/y/pull/3"
	if _, err := p.repo.SetRunPullRequestURL(context.Background(), p.id, other); err != nil {
		t.Fatal(err)
	}
	pubRefused(t, p.publish(pubRequest()), http.StatusConflict, "publication_pull_request_mismatch")
	if p.prURL(t) != other {
		t.Fatalf("link = %q", p.prURL(t))
	}
}

// TestPublishPullRequest_NewHeadAfterStoppedRecord: the opened row names the
// artifact of its own head.
func TestPublishPullRequest_NewHeadAfterStoppedRecord(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.AuditRepo = &pubStopAudit{Repository: p.audit, category: "pull_request_opened", stop: 1}
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "publication_unrecorded")
	p.srv.cfg.AuditRepo = p.audit
	p.setBranch(pubNext)
	p.compare(pubNext, 3, pubCommit(pubC1, "User", "alice", 10), pubCommit(pubHead, "User", "alice", 10), pubCommit(pubNext, "User", "alice", 10))
	req := pubRequest()
	req.HeadSHA, req.Commits = pubNext, []string{pubC1, pubHead, pubNext}
	out := p.mustPublish(t, req)
	row := ophLast(t, p.mcqFixture, &mcqRun{id: p.id, pr: out.PRNumber}, "pull_request_opened")
	var opened struct {
		Hash string `json:"content_hash"`
		Head string `json:"head_sha"`
	}
	_ = json.Unmarshal(row.Payload, &opened)
	art, err := p.srv.cfg.ArtifactRepo.GetByHash(context.Background(), mustStage(t, p), opened.Hash)
	if err != nil || opened.Head != pubNext || !strings.Contains(string(art.Content), pubNext) {
		t.Fatalf("opened row = %+v, artifact error %v", opened, err)
	}
}

// TestPublishPullRequest_PullRequestShowsHeadLate: the branch has the declared
// head and the pull request does not yet. The answer is to repeat the call.
func TestPublishPullRequest_PullRequestShowsHeadLate(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	p.gh.set(func() {
		p.gh.pub.onCreate = func() { p.gh.set(func() { p.gh.pub.lateHead = pubC1 }) }
	})
	w := p.publish(pubRequest())
	pubRefused(t, w, http.StatusBadGateway, "publication_forge_error")
	if !strings.Contains(w.Body.String(), `"retryable":true`) {
		t.Fatal(w.Body.String())
	}
	p.gh.set(func() { p.gh.prs[901].head = pubHead })
	p.mustPublish(t, pubRequest())
}

// pubRaceRuns opens the review gate just before this call's own transition, as
// a simultaneous call does.
type pubRaceRuns struct {
	run.Repository
	open func()
	once bool
}

func (r *pubRaceRuns) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if !r.once {
		r.once = true
		r.open()
	}
	return r.Repository.TransitionStage(ctx, id, to, c)
}

func TestPublishPullRequest_ReviewOpenedByAnotherCall(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	stage := mustStage(t, p)
	race := &pubRaceRuns{Repository: p.repo, open: func() { p.setStage(stage, run.StageStateAwaitingApproval) }}
	p.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: race}
	p.mustPublish(t, pubRequest())
	if !race.once || p.stageState(stage) != run.StageStateAwaitingApproval {
		t.Fatalf("race ran=%v, stage = %s", race.once, p.stageState(stage))
	}

	// A review that really did not open is an answer to repeat.
	p = newPub(t, ophSpec(ophAlice, ""))
	p.srv.cfg.Orchestrator = nil
	pubRefused(t, p.publish(pubRequest()), http.StatusInternalServerError, "review_initialization_failed")
	p.srv.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: p.repo}
	p.mustPublish(t, pubRequest())
	if st := p.stageState(mustStage(t, p)); st != run.StageStateAwaitingApproval {
		t.Fatalf("stage = %s", st)
	}
}

// TestPublishPullRequest_AddedGroup: an escalation that adds a group ends the
// publisher's own exception (point 6).
func TestPublishPullRequest_AddedGroup(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, faEscAddGroup))
	p.srv.cfg.IdentityProviders = map[string]identity.IdentityProvider{"github": &fakeIdentityProvider{member: true}}
	out := p.mustPublish(t, pubRequest())
	p.r = &mcqRun{id: p.id, pr: out.PRNumber, prURL: out.PRURL, branch: pubBranch}
	p.snapshot(ophBot, "alice")
	if d := faFold(t, p.mcqFixture, p.r, pubHead); d.approved() || d.VoucherException {
		t.Fatalf("fold = %s/%s, want the publisher's approval refused", d.Result, d.Reason)
	}
}

// TestPublishPullRequest_SecondRun: another run can neither publish the branch
// again nor merge the published pull request.
func TestPublishPullRequest_SecondRun(t *testing.T) {
	for _, members := range []string{ophAlice, ophBoth} {
		p := newPub(t, ophSpec(members, ""))
		out := p.mustPublish(t, pubRequest())
		second := p.newRun(t, ophSpec(members, ""))
		raw, _ := json.Marshal(pubRequest())
		pubRefused(t, p.publishRaw(pubAlice(), second, string(raw)), http.StatusConflict, "publication_pull_request_foreign")
		if _, err := p.repo.SetRunPullRequestURL(context.Background(), second, out.PRURL); err != nil {
			t.Fatal(err)
		}
		p.r = &mcqRun{id: second, pr: out.PRNumber, prURL: out.PRURL, branch: pubBranch}
		p.snapshot(ophBot, "bob")
		p.gh.setPermission("alice", "admin", "admin")
		row, err := p.repo.GetRun(context.Background(), second)
		if err != nil {
			t.Fatal(err)
		}
		h := p.srv.operatorPublicationHold(context.Background(), row, forgeApprovalDecision{VerifiedHead: pubHead})
		if h == nil || h.reason != publicationReasonBoundElsewhere {
			t.Fatalf("members %s: hold = %+v, want %s", members, h, publicationReasonBoundElsewhere)
		}
	}
}

// TestPublishPullRequest_Route: the route is registered behind the run's
// account check, which answers before the handler (point 2).
func TestPublishPullRequest_Route(t *testing.T) {
	p := newPub(t, ophSpec(ophAlice, ""))
	row, err := p.repo.GetRun(context.Background(), p.id)
	if err != nil {
		t.Fatal(err)
	}
	row.AccountID = uuid.NewString()
	p.srv.cfg.RunRepo = &reviewInitFaultRepo{Repository: p.repo, readOverride: row}
	w := httptest.NewRecorder()
	raw, _ := json.Marshal(pubRequest())
	mux := http.NewServeMux()
	p.srv.registerRoutes(mux)
	mux.ServeHTTP(w, withIdentity(httptest.NewRequest(http.MethodPost, "/v0/runs/"+p.id.String()+"/publish-pull-request", strings.NewReader(string(raw))), pubAlice()))
	pubRefused(t, w, http.StatusForbidden, "account_forbidden")
	p.requireRecord(t, 0, 0, 0, 0)
}
