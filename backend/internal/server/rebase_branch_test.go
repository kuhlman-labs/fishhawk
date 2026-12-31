package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/basedelta"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// --- E64.23 / #3125: fishhawk_rebase_run_branch ---

const (
	rebasePriorHeadSHA = "aaaa111111111111111111111111111111111111" // run branch tip before the advance
	rebaseNewHeadSHA   = "bbbb222222222222222222222222222222222222" // the merge commit / post-merge head
	rebaseBaseAdvance  = "cccc333333333333333333333333333333333333" // a commit the base advanced by
	rebaseBaseTipSHA   = "f0f0777777777777777777777777777777777777" // the base ref's tip at the advance (ADR-112 R1(a)(ii))
	rebaseBranchName   = "fishhawk/run/rebase-abc"
	rebaseBaseRef      = "main"
	rebasePRURL        = "https://github.com/x/y/pull/77"
)

// rebaseGitHub is rebase_branch_test's self-contained GitHub stub. It serves
// GET /pulls/{n} (head/base refs + a per-call head SHA sequence), GET
// /compare/{basehead...} (the BEHIND-PROBE) and POST /merges (the base
// advance), capturing the merge request body so the DIRECTION of the merge is
// assertable — an inversion would merge the run branch into the base branch,
// the worst failure available to this verb.
//
//   - headSHASeq, when non-empty, returns headSHASeq[min(i, len-1)] on the
//     i-th GET /pulls. Call 1 = the handler head read, call 2 = the lease
//     re-check, calls 3+ = the bounded post-merge re-read (#4199: an initial
//     read plus up to len(backoff) re-reads). This drives both the
//     lease-change case and the post-merge head classification.
//   - prStatusSeq mirrors it for status codes, so the post-merge re-read can
//     be failed independently of the earlier reads (condition 5).
//   - behindCommits is what the behind-probe compare returns: EMPTY means the
//     run branch already contains the base.
//   - compareByPair, keyed "<base>...<head>", serves that commit list for
//     exactly that pair (the ADR-090 D8 Amendment 1 vouch probe, #4368); a
//     pair absent from it falls back to behindCommits, so every behind-probe
//     fixture is unchanged.
//   - mergeStatus / mergeBody drive the merges endpoint (409 = conflict,
//     500 = merge_failed, 201 with or without a `sha`).
//   - onPRCall, when set, is invoked with the 1-based call number of every
//     GET /pulls before it is answered, so a test can act at a precise point
//     in the handler (e.g. cancel the request during the post-merge re-read).
//   - ADR-112 R1(a)(ii) advance integrity, FAITHFUL by default: GET
//     /git/ref/heads/{branch...} serves rebaseBaseTipSHA (baseTipSHA
//     overrides; baseTipStatus fails it, 404 = absent), and GET
//     /git/commits/{sha} answers the merge commit's parents as recorded at
//     POST /merges — [the last PR head served, the base tip served] — so a
//     clean advance verifies. wrongParent replaces the second parent;
//     commitStatus fails the read.
type rebaseGitHub struct {
	hits          atomic.Int32
	baseRef       string
	headRef       string
	headSHA       string
	headSHASeq    []string
	prStatusSeq   []int
	behindCommits []string
	compareByPair map[string][]string
	compareStatus int
	mergeStatus   int
	mergeBody     string
	onPRCall      func(n int)
	baseTipSHA    string
	baseTipStatus int
	wrongParent   string
	commitStatus  int

	mu           sync.Mutex
	prCallCount  int
	mergeCalls   []rebaseMergeCall
	lastHeadSent string
	baseTipSent  string
	mergeParents map[string][]string
	commitReads  int
	baseTipReads int
}

// rebaseMergeCall is one captured POST /merges request body.
type rebaseMergeCall struct {
	Base          string `json:"base"`
	Head          string `json:"head"`
	CommitMessage string `json:"commit_message"`
}

// merges returns a snapshot of every captured POST /merges body, in order.
func (g *rebaseGitHub) merges() []rebaseMergeCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]rebaseMergeCall(nil), g.mergeCalls...)
}

func newRebaseGitHubClient(t *testing.T, stub *rebaseGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, _ *http.Request) {
			stub.mu.Lock()
			stub.prCallCount++
			idx := stub.prCallCount - 1
			head := stub.headSHA
			if len(stub.headSHASeq) > 0 {
				i := idx
				if i >= len(stub.headSHASeq) {
					i = len(stub.headSHASeq) - 1
				}
				head = stub.headSHASeq[i]
			}
			status := http.StatusOK
			if len(stub.prStatusSeq) > 0 {
				i := idx
				if i >= len(stub.prStatusSeq) {
					i = len(stub.prStatusSeq) - 1
				}
				status = stub.prStatusSeq[i]
			}
			ref, base, hook := stub.headRef, stub.baseRef, stub.onPRCall
			stub.lastHeadSent = head
			stub.mu.Unlock()
			if hook != nil {
				hook(idx + 1)
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","head":{"sha":%q,"ref":%q},"base":{"ref":%q}}`,
				head, ref, base)
		})
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead...}",
		func(w http.ResponseWriter, r *http.Request) {
			stub.mu.Lock()
			status := stub.compareStatus
			commits := append([]string(nil), stub.behindCommits...)
			if listed, ok := stub.compareByPair[r.PathValue("basehead")]; ok {
				commits = append([]string(nil), listed...)
			}
			stub.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var sb strings.Builder
			sb.WriteString(`{"commits":[`)
			for i, sha := range commits {
				if i > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, `{"sha":%q}`, sha)
			}
			sb.WriteString(`]}`)
			_, _ = w.Write([]byte(sb.String()))
		})
	mux.HandleFunc("POST /repos/{owner}/{repo}/merges",
		func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var call rebaseMergeCall
			_ = json.Unmarshal(raw, &call)
			stub.mu.Lock()
			stub.mergeCalls = append(stub.mergeCalls, call)
			status, body := stub.mergeStatus, stub.mergeBody
			second := stub.baseTipSent
			if stub.wrongParent != "" {
				second = stub.wrongParent
			}
			if stub.mergeParents == nil {
				stub.mergeParents = map[string][]string{}
			}
			parents := []string{stub.lastHeadSent, second}
			stub.mu.Unlock()
			if status == 0 {
				status = http.StatusCreated
			}
			if body == "" {
				body = `{"sha":"` + rebaseNewHeadSHA + `"}`
			}
			var created struct {
				SHA string `json:"sha"`
			}
			if status == http.StatusCreated && json.Unmarshal([]byte(body), &created) == nil && created.SHA != "" {
				stub.mu.Lock()
				stub.mergeParents[created.SHA] = parents
				stub.mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		})
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/ref/heads/{branch...}",
		func(w http.ResponseWriter, _ *http.Request) {
			stub.mu.Lock()
			stub.baseTipReads++
			status, tip := stub.baseTipStatus, stub.baseTipSHA
			if tip == "" {
				tip = rebaseBaseTipSHA
			}
			if status == 0 || status == http.StatusOK {
				stub.baseTipSent = tip
			}
			stub.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"object":{"sha":%q}}`, tip)
		})
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/commits/{sha}",
		func(w http.ResponseWriter, r *http.Request) {
			stub.mu.Lock()
			stub.commitReads++
			status := stub.commitStatus
			parents := stub.mergeParents[r.PathValue("sha")]
			stub.mu.Unlock()
			if status != 0 && status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			var sb strings.Builder
			for i, p := range parents {
				if i > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, `{"sha":%q}`, p)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"sha":%q,"tree":{"sha":"tree-%s"},"parents":[%s]}`, r.PathValue("sha"), r.PathValue("sha"), sb.String())
		})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.hits.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &fakeTokenProvider{tok: "ghs_t"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
}

// withRebaseOperator injects an operator fhk_ token identity carrying
// write:stages — the only credential the rebase verb accepts. The shared
// withAuth helper is a scope-less cookie session, which rebase rejects
// (write:stages is enforced UNCONDITIONALLY with no cookie-session bypass).
func withRebaseOperator(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:stages"},
	}))
}

// postRebaseBranch posts a rebase-branch request with the given identity
// mutator and JSON body.
func postRebaseBranch(t *testing.T, s *Server, runID uuid.UUID, body rebaseBranchRequest,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	return postRebaseBranchRaw(t, s, runID, runID.String(), raw, withID)
}

// postRebaseBranchRaw posts an arbitrary (possibly malformed) body under an
// arbitrary run_id path value, so the decode-error and malformed-uuid paths
// are reachable.
func postRebaseBranchRaw(t *testing.T, s *Server, runID uuid.UUID, pathRunID string, raw []byte,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+pathRunID+"/rebase-branch", bytes.NewReader(raw))
	req.SetPathValue("run_id", pathRunID)
	w := httptest.NewRecorder()
	s.handleRebaseRunBranch(w, withID(req))
	return w
}

// rebaseSeed is everything a rebase test asserts against.
type rebaseSeed struct {
	s       *Server
	stub    *rebaseGitHub
	au      *auditFake
	rr      *promptRunRepo
	creator *vouchCheckCreator
	runID   uuid.UUID
	review  *run.Stage
	// bearer is a REAL operator API token carrying write:stages, so the
	// full-span test can drive the shipped route through s.Handler() rather
	// than injecting an identity into the context by hand.
	bearer string
}

// rebaseOpts tweaks the seeded world.
type rebaseOpts struct {
	noReviewStage  bool
	noInstallation bool
	repo           string
	noPRURL        bool
	noPublisher    bool
	// verifySpec, when set, is the run's cached workflow spec, so the
	// merge-candidate producer sees a declared verify command (ADR-090 D4).
	verifySpec string
}

// seedRebaseRun wires a run + GitHub stub + a REAL auditcheckpublisher over a
// fake CheckRunCreator, so one test observes the HTTP response, the forge
// calls, the appended audit entries and the published Check Run together.
func seedRebaseRun(t *testing.T, stub *rebaseGitHub, opt rebaseOpts) *rebaseSeed {
	t.Helper()
	gh := newRebaseGitHubClient(t, stub)
	runID := uuid.New()
	repoName := "x/y"
	if opt.repo != "" {
		repoName = opt.repo
	}
	prURL := rebasePRURL
	runRow := &run.Run{ID: runID, Repo: repoName, State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	if opt.noInstallation {
		runRow.InstallationID = nil
	}
	if opt.noPRURL {
		runRow.PullRequestURL = nil
	}
	if opt.verifySpec != "" {
		runRow.WorkflowSpec = []byte(opt.verifySpec)
		runRow.WorkflowID = "feature_change"
	}
	implStage := &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateSucceeded}
	// Built directly rather than via newLineageServer so the APITokenRepo is
	// present in the Config New() consumes — the auth middleware is wired at
	// construction, so a repo assigned afterwards never authenticates and the
	// full-span test would only ever see a 401.
	tokenRepo, bearer := mcpTestTokens(t, "write:stages")
	au := newAuditFake()
	rr := newPromptRunRepo()
	rr.getStages[implStage.ID] = implStage
	rr.getRuns[runID] = runRow
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  newSigningFake(),
		ArtifactRepo: newFakeArtifactRepo(),
		AuditRepo:    au,
		RunRepo:      rr,
		GitHub:       gh,
		APITokenRepo: tokenRepo,
	})
	// #4199: the post-merge head re-read backs off between reads; a lagging or
	// failing stub must never sleep the ~10s production budget.
	s.postMergeHeadReadBackoff = testPostMergeHeadReadBackoff()

	stages := []*run.Stage{implStage}
	var review *run.Stage
	if !opt.noReviewStage {
		review = &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeReview,
			State: run.StageStateAwaitingApproval, Sequence: 2}
		rr.getStages[review.ID] = review
		stages = append(stages, review)
	}
	rr.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: stages}

	var creator *vouchCheckCreator
	if !opt.noPublisher {
		creator = &vouchCheckCreator{}
		pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
			GitHub:      creator,
			Runs:        rr,
			Artifacts:   s.cfg.ArtifactRepo,
			Audit:       au,
			ExternalURL: "https://app.fishhawk.example.com",
		})
		if pub == nil {
			t.Fatal("publisher nil")
		}
		s.auditCheckPublisher = pub
	}
	return &rebaseSeed{s: s, stub: stub, au: au, rr: rr, creator: creator, runID: runID, review: review, bearer: bearer}
}

// testPostMergeHeadReadBackoff is the scaled re-read schedule every seeded
// rebase server uses: the production shape (five re-reads) at millisecond
// steps.
func testPostMergeHeadReadBackoff() []time.Duration {
	d := timescale.D(time.Millisecond)
	return []time.Duration{d, d, d, d, d}
}

// cleanRebaseStub is the standard BEHIND stub: the run branch is one commit
// behind the base, the merges endpoint succeeds, and the post-merge PR read
// reports the new head.
func cleanRebaseStub() *rebaseGitHub {
	return &rebaseGitHub{
		baseRef:       rebaseBaseRef,
		headRef:       rebaseBranchName,
		headSHA:       rebasePriorHeadSHA,
		headSHASeq:    []string{rebasePriorHeadSHA, rebasePriorHeadSHA, rebaseNewHeadSHA},
		behindCommits: []string{rebaseBaseAdvance},
	}
}

// upToDateRebaseStub is the standard ALREADY-CONTAINS-BASE stub: the
// behind-probe returns zero commits.
func upToDateRebaseStub() *rebaseGitHub {
	return &rebaseGitHub{
		baseRef:       rebaseBaseRef,
		headRef:       rebaseBranchName,
		headSHA:       rebaseNewHeadSHA,
		behindCommits: nil,
	}
}

// auditEntries returns every appended entry of the given category.
func auditEntries(au *auditFake, category string) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for i := range au.appended {
		if au.appended[i].Category == category {
			out = append(out, au.appended[i])
		}
	}
	return out
}

// branchRebasedAudit finds the branch_rebased audit entry, if any.
func branchRebasedAudit(au *auditFake) *audit.ChainAppendParams {
	if e := auditEntries(au, CategoryBranchRebased); len(e) > 0 {
		return &e[0]
	}
	return nil
}

// checkPublications returns a snapshot of every recorded Check Run creation.
func checkPublications(c *vouchCheckCreator) []string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.calls))
	for _, p := range c.calls {
		out = append(out, p.HeadSHA)
	}
	return out
}

// assertNoWriteBeforeMerge is REFUSAL RULE (a), stated explicitly and
// separately from rule (b) below: EVERY refusal classified BEFORE a merge is
// attempted — the whole auth ladder, confirm, the determinability ladder, the
// behind-probe error and the lease re-check — must record ZERO merge POSTs,
// NO branch_rebased audit entry and ZERO check publications.
func assertNoWriteBeforeMerge(t *testing.T, sd *rebaseSeed) {
	t.Helper()
	if m := sd.stub.merges(); len(m) != 0 {
		t.Errorf("merge POSTs = %d, want 0 on a refusal classified before any merge: %+v", len(m), m)
	}
	if a := branchRebasedAudit(sd.au); a != nil {
		t.Error("branch_rebased audit entry written on a refusal classified before any merge")
	}
	if p := checkPublications(sd.creator); len(p) != 0 {
		t.Errorf("check publications = %v, want none on a refusal classified before any merge", p)
	}
}

// assertMergeAttemptedNothingWritten is REFUSAL RULE (b), the sibling of rule
// (a) and deliberately NOT the same assertion: rebase_conflict and
// rebase_merge_failed are DISCOVERED by the merges endpoint itself, so
// exactly ONE merge POST must have occurred. What must be absent is
// everything AFTER it: no branch_rebased entry, no check publication, no
// re-park.
func assertMergeAttemptedNothingWritten(t *testing.T, sd *rebaseSeed) {
	t.Helper()
	if m := sd.stub.merges(); len(m) != 1 {
		t.Errorf("merge POSTs = %d, want exactly 1 (the refusal is discovered BY the merges endpoint)", len(m))
	}
	if a := branchRebasedAudit(sd.au); a != nil {
		t.Error("branch_rebased audit entry written after a failed merge")
	}
	if p := checkPublications(sd.creator); len(p) != 0 {
		t.Errorf("check publications = %v, want none after a failed merge", p)
	}
	if transitionedTo(sd.rr, run.StageStatePending) {
		t.Error("the review gate was re-parked after a failed merge")
	}
}

// TestRebaseRunBranch_MergesBaseIntoRunBranch is the DIRECTION assertion. It
// reads the CAPTURED POST /merges body and requires base == the RUN BRANCH and
// head == the BASE REF. GitHub's merges API treats `base` as the branch that
// RECEIVES the merge, so an inversion here would merge the run branch into
// main — the worst failure available to this verb, and one no compiler and no
// status code would catch.
func TestRebaseRunBranch_MergesBaseIntoRunBranch(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "base advanced", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	merges := sd.stub.merges()
	if len(merges) != 1 {
		t.Fatalf("merge POSTs = %d, want 1", len(merges))
	}
	if merges[0].Base != rebaseBranchName {
		t.Errorf("merge base = %q, want the RUN BRANCH %q (an inversion would merge the run branch into the base branch)",
			merges[0].Base, rebaseBranchName)
	}
	if merges[0].Head != rebaseBaseRef {
		t.Errorf("merge head = %q, want the BASE REF %q", merges[0].Head, rebaseBaseRef)
	}
	if !strings.Contains(merges[0].CommitMessage, rebaseBranchName) ||
		!strings.Contains(merges[0].CommitMessage, rebaseBaseRef) ||
		!strings.Contains(merges[0].CommitMessage, "fishhawk_rebase_run_branch") {
		t.Errorf("commit message must name the run, the base ref and the verb: %q", merges[0].CommitMessage)
	}

	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.PriorHeadSHA != rebasePriorHeadSHA || resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("prior/new head = %q/%q, want %q/%q",
			resp.PriorHeadSHA, resp.NewHeadSHA, rebasePriorHeadSHA, rebaseNewHeadSHA)
	}
	if resp.AlreadyUpToDate {
		t.Error("already_up_to_date = true on a real advance")
	}
	if resp.BaseRef != rebaseBaseRef || resp.Branch != rebaseBranchName {
		t.Errorf("base_ref/branch = %q/%q", resp.BaseRef, resp.Branch)
	}
	// SHIPPED-MESSAGE PIN: the mechanism note states the merge-commit
	// mechanism, so the verb's name cannot mislead a reader of the response.
	if !strings.Contains(resp.MechanismNote, "merge commit") {
		t.Errorf("mechanism_note must state the merge-commit mechanism: %q", resp.MechanismNote)
	}
	if resp.ReparkedReviewStageID != sd.review.ID.String() {
		t.Errorf("reparked_review_stage_id = %q, want %q", resp.ReparkedReviewStageID, sd.review.ID)
	}
}

// TestRebaseRunBranch_AlreadyContainsBase_SkipsMergeEntirely is the
// BLOCKER-1 sibling: a zero-commit behind-probe short-circuits with NO POST
// /merges recorded at all, so "already contains the base" and "the merge
// returned no sha" are distinguished by the PROBE, never by MergeBranch's
// ambiguous ("", nil) return. It is STILL a 200 that re-parks and republishes.
func TestRebaseRunBranch_AlreadyContainsBase_SkipsMergeEntirely(t *testing.T) {
	sd := seedRebaseRun(t, upToDateRebaseStub(), rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "retry", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if m := sd.stub.merges(); len(m) != 0 {
		t.Fatalf("merge POSTs = %d, want 0 — the behind-probe must short-circuit the merge entirely", len(m))
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AlreadyUpToDate {
		t.Error("already_up_to_date = false on a zero-commit behind-probe")
	}
	if resp.MergeCommitSHA != "" {
		t.Errorf("merge_commit_sha = %q, want empty (no merge was attempted)", resp.MergeCommitSHA)
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the current head %q", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	// The shared tail still ran: re-parked, audited AND republished.
	if !transitionedTo(sd.rr, run.StageStatePending) || !transitionedTo(sd.rr, run.StageStateAwaitingApproval) {
		t.Error("the already-contains-base arm must still re-park the review gate")
	}
	if branchRebasedAudit(sd.au) == nil {
		t.Error("the already-contains-base arm must still write a branch_rebased entry")
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at %q", got, rebaseNewHeadSHA)
	}
}

// TestRebaseRunBranch_UndecodableMergeSHAStillPublishesAtLiveHead is the
// BLOCKER-1 proof: the merges endpoint returns a 201 carrying NO `sha` (the
// deliberately benign ("", nil) shape pinned by githubclient's
// TestMergeBranch_MergedMissingSHAIsBenign), while the post-merge PR read
// reports the new head. The handler must publish at the LIVE head regardless,
// proving it never reads ("", nil) as a signal.
func TestRebaseRunBranch_UndecodableMergeSHAStillPublishesAtLiveHead(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeBody = `{"no_sha_here":true}`
	sd := seedRebaseRun(t, stub, rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.MergeCommitSHA != "" {
		t.Errorf("merge_commit_sha = %q, want empty on an undecodable 201", resp.MergeCommitSHA)
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the LIVE head %q (the authoritative re-read, not the merge return)",
			resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	if resp.AlreadyUpToDate {
		t.Error("already_up_to_date = true — an undecodable merge sha must NOT be read as already-up-to-date")
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at the live head %q", got, rebaseNewHeadSHA)
	}
	if resp.PostMergeHeadRead != postMergeHeadReadReadBack {
		t.Errorf("post_merge_head_read = %q, want %q (undecodable merge sha, re-read head differs from the prior head)",
			resp.PostMergeHeadRead, postMergeHeadReadReadBack)
	}
}

// TestRebaseRunBranch_PublishFailsThenReinvokeRepublishesAtHead is the
// BLOCKER-2 control: the idempotent retry the republish warning advertises
// must be REAL. Invocation 1 merges successfully with the CheckRunCreator
// erroring (200, republished:false, warning naming re-invocation). The stub is
// then moved to the post-merge world (the branch contains the base, the head
// is the merge commit) and the creator recovers. Invocation 2 must issue NO
// second merge, report already_up_to_date, and PUBLISH the check at the
// post-merge head.
//
// COUNTERFACTUAL c1 is anchored here: deleting the already-contains-base arm's
// re-park + republish tail turns this RED on zero check publications after
// invocation 2 — a state read-back, not an error-identity assertion.
func TestRebaseRunBranch_PublishFailsThenReinvokeRepublishesAtHead(t *testing.T) {
	stub := cleanRebaseStub()
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	sd.creator.mu.Lock()
	sd.creator.err = errBoom
	sd.creator.mu.Unlock()

	w1 := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w1.Code != http.StatusOK {
		t.Fatalf("invocation 1 status = %d, want 200:\n%s", w1.Code, w1.Body.String())
	}
	var r1 rebaseBranchResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &r1); err != nil {
		t.Fatalf("unmarshal 1: %v", err)
	}
	if r1.AuditCheckRepublished {
		t.Fatal("invocation 1 audit_check_republished = true, want false (the publish failed)")
	}
	// SHIPPED-MESSAGE PIN: the warning must name the re-invocation retry.
	if !strings.Contains(r1.AuditCheckRepublishWarning, "fishhawk_rebase_run_branch") {
		t.Errorf("republish warning must name the re-invoke retry: %q", r1.AuditCheckRepublishWarning)
	}

	// Move the world to the post-merge state: the branch now CONTAINS the
	// base and its head is the merge commit. Recover the publisher.
	stub.mu.Lock()
	stub.behindCommits = nil
	stub.headSHA = rebaseNewHeadSHA
	stub.headSHASeq = nil
	stub.mu.Unlock()
	sd.creator.mu.Lock()
	sd.creator.err = nil
	sd.creator.mu.Unlock()
	mergesAfterFirst := len(stub.merges())

	w2 := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "retry the dropped check re-post", Confirm: true}, withRebaseOperator)
	if w2.Code != http.StatusOK {
		t.Fatalf("invocation 2 status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var r2 rebaseBranchResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &r2); err != nil {
		t.Fatalf("unmarshal 2: %v", err)
	}
	if len(stub.merges()) != mergesAfterFirst {
		t.Errorf("invocation 2 issued a second merge POST (%d then %d); the behind-probe must short-circuit it",
			mergesAfterFirst, len(stub.merges()))
	}
	if !r2.AlreadyUpToDate {
		t.Error("invocation 2 already_up_to_date = false, want true")
	}
	if !r2.AuditCheckRepublished {
		t.Errorf("invocation 2 audit_check_republished = false — the advertised retry is not real:\n%s", w2.Body.String())
	}
	if r2.AuditCheckRepublishWarning != "" {
		t.Errorf("invocation 2 warning non-empty on success: %q", r2.AuditCheckRepublishWarning)
	}
	// STATE READ-BACK (the counterfactual vehicle): a Check Run WAS published
	// at the post-merge head on the retry.
	pubs := checkPublications(sd.creator)
	if len(pubs) == 0 || pubs[len(pubs)-1] != rebaseNewHeadSHA {
		t.Fatalf("check publications = %v, want the last one at the post-merge head %q", pubs, rebaseNewHeadSHA)
	}
}

// TestRebaseRunBranch_PostMergeHeadReadFails_NoPublication is BINDING
// CONDITION 5: when the merge SUCCEEDS but the new head is genuinely UNKNOWN,
// the handler must NOT fall back to publishing at "no override" — that
// resolves to the PRE-merge audit-recorded head, which is exactly the
// staleness this verb exists to remove, and would make the verb cause the bug
// it fixes. It must skip publication entirely, return 200, and name the
// re-invocation retry in the warning.
//
// Since #4199 the head is unknown only when the merge sha did NOT decode AND
// every post-merge re-read failed: a decoded merge sha is itself the new head
// (TestRebaseRunBranch_PostMergeReadUnreadable_AnchorsOnMergeCommit). So the
// merges endpoint returns the benign undecodable 201 here.
func TestRebaseRunBranch_PostMergeHeadReadFails_NoPublication(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeBody = `{"no_sha_here":true}` // the benign undecodable 201
	// PR reads: 1 = handler head, 2 = lease re-check, 3+ = the bounded
	// post-merge re-read, every one of which now fails.
	stub.prStatusSeq = []int{http.StatusOK, http.StatusOK, http.StatusInternalServerError}
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	// DISCRIMINATION, seeded BY CONSTRUCTION: the run carries a PRE-merge
	// head-report entry, so a fallback to "no override" would resolve to
	// rebasePriorHeadSHA and PUBLISH there. Without this seed the publisher's
	// head resolution finds nothing and publishes nothing anyway, and the
	// counterfactual comes back GREEN with the forbidden fallback restored —
	// i.e. the test would not be pinning the control at all.
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the merge already happened; a refusal would misreport a completed write):\n%s",
			w.Code, w.Body.String())
	}
	if m := sd.stub.merges(); len(m) != 1 {
		t.Fatalf("merge POSTs = %d, want 1", len(m))
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.NewHeadSHA != "" {
		t.Errorf("new_head_sha = %q, want empty (the head is unknown)", resp.NewHeadSHA)
	}
	if resp.AuditCheckRepublished {
		t.Error("audit_check_republished = true with an unknown head")
	}
	if !strings.Contains(resp.AuditCheckRepublishWarning, "fishhawk_rebase_run_branch") {
		t.Errorf("warning must name re-invocation: %q", resp.AuditCheckRepublishWarning)
	}
	// THE CONTROL, read back as committed state: NO publication happened at
	// all. A fallback to "no override" would have published at the PRE-merge
	// head, which is the staleness this verb removes.
	if pubs := checkPublications(sd.creator); len(pubs) != 0 {
		t.Errorf("check publications = %v, want NONE — publishing at an unknown head resolves to the stale PRE-merge head %q, which is exactly the staleness this verb exists to remove",
			pubs, rebasePriorHeadSHA)
	}
}

// --- REFUSAL RULE (a): classified BEFORE any merge ---

// TestRebaseRunBranch_RefusalsBeforeAnyMerge covers every refusal the handler
// classifies BEFORE attempting a merge. Each asserts its own error code AND
// rule (a): zero merge POSTs, no branch_rebased entry, zero check
// publications.
func TestRebaseRunBranch_RefusalsBeforeAnyMerge(t *testing.T) {
	otherRunID := uuid.New()

	cases := []struct {
		name     string
		stub     func() *rebaseGitHub
		opts     rebaseOpts
		withID   func(*http.Request) *http.Request
		body     *rebaseBranchRequest
		raw      []byte
		pathID   string
		nilForge bool
		want     int
		code     string
	}{
		{
			name: "anonymous",
			withID: func(req *http.Request) *http.Request {
				return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{}))
			},
			want: http.StatusUnauthorized, code: "authentication_required",
		},
		{
			// COUNTERFACTUAL c2 vehicle. Seeded BY CONSTRUCTION with a
			// DISTINCT unrelated run-bound subject, so deleting the guard
			// admits the request and the merge POST + branch_rebased entry
			// appear — the state read-back, not the status code.
			name: "run-bound agent token rejected outright",
			withID: func(req *http.Request) *http.Request {
				return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
					Subject: "mcp:run:" + otherRunID.String(),
					TokenID: "tok-agent",
					Scopes:  []string{"mcp:read", "write:stages"},
				}))
			},
			want: http.StatusForbidden, code: "run_token_forbidden",
		},
		{
			name: "token without write:stages",
			withID: func(req *http.Request) *http.Request {
				return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
					Subject: "github:ops", TokenID: "tok-x", Scopes: []string{"read:runs"},
				}))
			},
			want: http.StatusForbidden, code: "insufficient_scope",
		},
		{
			// The cookie-session shape (empty TokenID, no scopes) — the
			// sibling handlers wave it past their scope gate; this one must
			// NOT.
			name:   "cookie session with empty TokenID",
			withID: withAuth,
			want:   http.StatusForbidden, code: "insufficient_scope",
		},
		{
			// COUNTERFACTUAL c4 vehicle.
			name: "confirm absent",
			body: &rebaseBranchRequest{Reason: "no confirm"},
			want: http.StatusBadRequest, code: "confirmation_required",
		},
		{
			name: "confirm explicitly false",
			body: &rebaseBranchRequest{Reason: "no", Confirm: false},
			want: http.StatusBadRequest, code: "confirmation_required",
		},
		{
			name: "malformed run_id", pathID: "not-a-uuid",
			want: http.StatusBadRequest, code: "validation_failed",
		},
		{
			name: "undecodable body", raw: []byte(`{"confirm":`),
			want: http.StatusBadRequest, code: "validation_failed",
		},
		{
			name: "nil GitHub client", nilForge: true,
			want: http.StatusServiceUnavailable, code: "rebase_unconfigured",
		},
		{
			name: "run has no installation", opts: rebaseOpts{noInstallation: true},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "unparseable repo", opts: rebaseOpts{repo: "not-an-owner-slash-name-at-all"},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "no tracked pull request", opts: rebaseOpts{noPRURL: true},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "GetPullRequest error",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.prStatusSeq = []int{http.StatusInternalServerError}
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "empty head sha",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.headSHASeq = []string{""}
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "empty head branch",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.headRef = ""
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "empty base ref",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.baseRef = ""
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			name: "behind-probe compare error",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.compareStatus = http.StatusInternalServerError
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
		{
			// COUNTERFACTUAL c3 vehicle. The head-SHA sequence differs BY
			// CONSTRUCTION at the lease re-check (call 2), so deleting the
			// re-check lets a POST /merges be recorded against a stale
			// classification.
			name: "lease re-check sees a concurrent push",
			stub: func() *rebaseGitHub {
				st := cleanRebaseStub()
				st.headSHASeq = []string{rebasePriorHeadSHA, "9999999999999999999999999999999999999999", rebaseNewHeadSHA}
				return st
			},
			want: http.StatusUnprocessableEntity, code: "rebase_not_determinable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mk := cleanRebaseStub
			if tc.stub != nil {
				mk = tc.stub
			}
			sd := seedRebaseRun(t, mk(), tc.opts)
			if tc.nilForge {
				sd.s.cfg.GitHub = nil
			}
			withID := withRebaseOperator
			if tc.withID != nil {
				withID = tc.withID
			}
			body := rebaseBranchRequest{Reason: "r", Confirm: true}
			if tc.body != nil {
				body = *tc.body
			}
			raw := tc.raw
			if raw == nil {
				raw, _ = json.Marshal(body)
			}
			pathID := sd.runID.String()
			if tc.pathID != "" {
				pathID = tc.pathID
			}
			w := postRebaseBranchRaw(t, sd.s, sd.runID, pathID, raw, withID)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d:\n%s", w.Code, tc.want, w.Body.String())
			}
			if !bytes.Contains(w.Body.Bytes(), []byte(tc.code)) {
				t.Errorf("body missing %q: %s", tc.code, w.Body.String())
			}
			assertNoWriteBeforeMerge(t, sd)
		})
	}
}

// TestRebaseRunBranch_RunNotFound covers the 404, which needs a run id absent
// from the repo rather than a seeded one.
func TestRebaseRunBranch_RunNotFound(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	missing := uuid.New()

	raw, _ := json.Marshal(rebaseBranchRequest{Confirm: true})
	w := postRebaseBranchRaw(t, sd.s, missing, missing.String(), raw, withRebaseOperator)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_not_found")) {
		t.Errorf("body missing run_not_found: %s", w.Body.String())
	}
	assertNoWriteBeforeMerge(t, sd)
}

// --- REFUSAL RULE (b): DISCOVERED by the merges endpoint ---

// conflictRebaseStub is the standard CONFLICTING stub: the run branch is
// behind, and the merges endpoint answers 409.
func conflictRebaseStub() *rebaseGitHub {
	stub := cleanRebaseStub()
	stub.mergeStatus = http.StatusConflict
	stub.mergeBody = `{"message":"Merge conflict"}`
	return stub
}

// assertConflictWroteNothingToTheBranch is the trigger arm's sibling of
// refusal rule (b). EXACTLY ONE merge POST occurred (that is how the conflict
// is discovered) and nothing that would touch the BRANCH followed it: no
// branch_rebased entry and no check re-post. Deliberately NOT
// assertMergeAttemptedNothingWritten, which also forbids a re-park to
// pending — on the 202 arm the re-park is the whole point.
func assertConflictWroteNothingToTheBranch(t *testing.T, sd *rebaseSeed) {
	t.Helper()
	if m := sd.stub.merges(); len(m) != 1 {
		t.Errorf("merge POSTs = %d, want exactly 1 (the conflict is discovered BY the merges endpoint)", len(m))
	}
	if a := branchRebasedAudit(sd.au); a != nil {
		t.Error("branch_rebased audit entry written on a conflict — nothing was merged")
	}
	if p := checkPublications(sd.creator); len(p) != 0 {
		t.Errorf("check publications = %v, want none on a conflict", p)
	}
}

// TestRebaseRunBranch_ConflictTriggersPass is the 202 TRIGGER ARM (E64.62 /
// #3202) and remains COUNTERFACTUAL c5's vehicle: the merges endpoint is
// hardwired to 409 BY CONSTRUCTION, so deleting the
// errors.Is(merr, forge.ErrMergeConflict) branch collapses this to a 502
// rebase_merge_failed and no pass is ever authorized.
func TestRebaseRunBranch_ConflictTriggersPass(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})
	impl := crImplementStage(t, sd)

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	var got rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode 202 body: %v\n%s", err, w.Body.String())
	}
	if !got.ConflictResolutionTriggered {
		t.Error("202 body must carry conflict_resolution_triggered — without it the result is shaped exactly like a success with an empty head")
	}
	if got.ConflictResolutionStageID != impl.ID.String() {
		t.Errorf("conflict_resolution_stage_id = %q, want the re-opened implement stage %s",
			got.ConflictResolutionStageID, impl.ID)
	}
	if got.ConflictResolutionPass != 1 {
		t.Errorf("conflict_resolution_pass = %d, want 1", got.ConflictResolutionPass)
	}
	if !strings.Contains(got.ConflictResolutionNote, "NOTHING was written") {
		t.Errorf("conflict_resolution_note must state that nothing was written: %q", got.ConflictResolutionNote)
	}
	if !strings.Contains(got.ConflictResolutionNote, "fishhawk_await_stage") {
		t.Errorf("conflict_resolution_note must name the await-then-re-invoke route: %q", got.ConflictResolutionNote)
	}
	// A 202 must never look like an advance.
	if got.NewHeadSHA != "" || got.MergeCommitSHA != "" {
		t.Errorf("202 reported new_head_sha=%q merge_commit_sha=%q, want both empty", got.NewHeadSHA, got.MergeCommitSHA)
	}

	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 1 {
		t.Errorf("stage_conflict_resolution_triggered entries = %d, want 1", n)
	}
	if impl.State != run.StageStatePending {
		t.Errorf("implement stage state = %q, want pending (re-opened for the pass)", impl.State)
	}
	assertConflictWroteNothingToTheBranch(t, sd)
}

// TestRebaseRunBranch_ConflictConsumesNoFixupBudget pins the issue's second
// acceptance criterion structurally: a triggered pass writes its OWN category
// and the fix-up counter is unmoved.
func TestRebaseRunBranch_ConflictConsumesNoFixupBudget(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202:\n%s", w.Code, w.Body.String())
	}
	if n := len(auditEntries(sd.au, CategoryStageFixupTriggered)); n != 0 {
		t.Errorf("stage_fixup_triggered entries = %d, want 0 — the pass has its OWN budget", n)
	}
}

// TestRebaseRunBranch_ConflictBudgetSpentFailsClosed: with the ceiling-of-one
// already spent by a REFUSED pass, the conflict arm returns to TODAY'S
// fail-closed 422, now naming the failed pass, its refusal reason and the
// resolve-push-vouch route. Rule (b) applies in full — including no re-park,
// because no second pass is started.
func TestRebaseRunBranch_ConflictBudgetSpentFailsClosed(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})
	impl := crImplementStage(t, sd)
	seedConflictTrigger(sd, impl.ID, 1)
	seedConflictFailure(sd, impl.ID, 1, "conflict_resolution_residual_marker")

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		"rebase_conflict",
		"NOTHING was written",
		"Conflict-resolution pass 1 already ran and was REFUSED",
		"conflict_resolution_residual_marker",
		"fishhawk_vouch_commit",
		"fishhawk_reset_run_branch",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the budget-spent refusal must contain %q:\n%s", want, body)
		}
	}
	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 1 {
		t.Errorf("trigger entries = %d, want 1 (the seeded one) — the ceiling must not authorize a second pass", n)
	}
	assertMergeAttemptedNothingWritten(t, sd)
	if impl.State != run.StageStateSucceeded {
		t.Errorf("implement stage state = %q, want succeeded (untouched at the ceiling)", impl.State)
	}
}

// TestRebaseRunBranch_ConflictNoPassStartableFailsClosed: a run with no
// implement stage cannot host a pass at all, so the conflict arm keeps today's
// fail-closed 422 on the FIRST invocation.
func TestRebaseRunBranch_ConflictNoPassStartableFailsClosed(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})
	sd.rr.stagesByRunID[sd.runID] = []*run.Stage{sd.review}

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "no implement stage") {
		t.Errorf("the refusal must name why no pass was startable:\n%s", body)
	}
	if !strings.Contains(body, "fishhawk_vouch_commit") {
		t.Errorf("the refusal must name the fallback route:\n%s", body)
	}
	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 0 {
		t.Errorf("trigger entries = %d, want 0", n)
	}
	assertMergeAttemptedNothingWritten(t, sd)
}

// postRebaseBranchRoute drives the SHIPPED route — s.Handler() on an
// httptest.Server, with the seed's real operator bearer — so the request
// crosses the auth middleware, the handler, the conflict arm and its
// run.FixupApplicable pre-flight. It returns the status and the body.
func postRebaseBranchRoute(t *testing.T, sd *rebaseSeed) (int, string) {
	t.Helper()
	srv := httptest.NewServer(sd.s.Handler())
	defer srv.Close()
	raw, _ := json.Marshal(rebaseBranchRequest{Confirm: true})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		srv.URL+"/v0/runs/"+sd.runID.String()+"/rebase-branch", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+sd.bearer)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestRebaseRunBranch_ConflictAcceptanceUnsettledSpendsNoBudget is #4304 end
// to end. In the feature_change shape the review gate is held closed by an
// acceptance stage that has not settled; the conflict arm used to append its
// ceiling-of-one trigger and only THEN learn the re-open was refused, so no
// pass could ever run. Now the 422 names the acceptance precondition, nothing
// is written, and once acceptance settles a re-invocation gets pass 1.
func TestRebaseRunBranch_ConflictAcceptanceUnsettledSpendsNoBudget(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})
	impl := crImplementStage(t, sd)
	acc := crSeedAcceptance(sd, run.StageStateAwaitingHostDispatch)

	code, body := postRebaseBranchRoute(t, sd)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", code, body)
	}
	var errBody struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &errBody); err != nil {
		t.Fatalf("decode 422 body: %v\n%s", err, body)
	}
	if errBody.Error.Code != "rebase_conflict" {
		t.Errorf("error code = %q, want rebase_conflict", errBody.Error.Code)
	}
	for _, want := range []string{
		"acceptance stage", "must settle first", "re-invoke fishhawk_rebase_run_branch",
		"NO conflict-resolution budget was spent", "If the precondition cannot be cleared",
	} {
		if !strings.Contains(errBody.Error.Message, want) {
			t.Errorf("422 message missing %q:\n%s", want, errBody.Error.Message)
		}
	}
	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 0 {
		t.Fatalf("trigger entries = %d, want 0 — the refused call must spend no budget", n)
	}
	assertMergeAttemptedNothingWritten(t, sd)

	// Acceptance settles and the review gate parks; the operator re-invokes.
	// C5: drop the per-call head sequence, so the second call reads the same
	// run-branch head the first did and the trigger's anchor is assertable.
	acc.State = run.StageStateSucceeded
	sd.review.State = run.StageStateAwaitingApproval
	sd.stub.mu.Lock()
	sd.stub.headSHASeq = nil
	sd.stub.mu.Unlock()

	code, body = postRebaseBranchRoute(t, sd)
	if code != http.StatusAccepted {
		t.Fatalf("re-invoke status = %d, want 202:\n%s", code, body)
	}
	var got rebaseBranchResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode 202 body: %v\n%s", err, body)
	}
	if !got.ConflictResolutionTriggered || got.ConflictResolutionPass != 1 {
		t.Errorf("202 body = %+v, want conflict_resolution_triggered with pass 1", got)
	}
	entries := auditEntries(sd.au, CategoryStageConflictResolutionTriggered)
	if len(entries) != 1 {
		t.Fatalf("trigger entries = %d, want exactly 1", len(entries))
	}
	var trig conflictResolutionTrigger
	if err := json.Unmarshal(entries[0].Payload, &trig); err != nil {
		t.Fatalf("decode trigger: %v", err)
	}
	if trig.ExpectedHeadSHA != rebasePriorHeadSHA || trig.Pass != 1 {
		t.Errorf("trigger = %+v, want expected_head_sha %s and pass 1", trig, rebasePriorHeadSHA)
	}
	if impl.State != run.StageStatePending {
		t.Errorf("implement stage state = %q, want pending (re-opened for pass 1)", impl.State)
	}
}

// TestRebaseRunBranch_ConflictTerminalRunSpendsNoBudget: a terminal run's
// stages can never be re-opened, so the conflict arm refuses BEFORE the
// trigger is recorded, without a re-invoke instruction the operator cannot act
// on (C1).
func TestRebaseRunBranch_ConflictTerminalRunSpendsNoBudget(t *testing.T) {
	sd := seedRebaseRun(t, conflictRebaseStub(), rebaseOpts{})
	sd.rr.getRuns[sd.runID].State = run.StateCancelled

	code, body := postRebaseBranchRoute(t, sd)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422:\n%s", code, body)
	}
	for _, want := range []string{"rebase_conflict", "already terminal", "NO conflict-resolution budget was spent", "fishhawk_vouch_commit"} {
		if !strings.Contains(body, want) {
			t.Errorf("422 body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "re-invoke fishhawk_rebase_run_branch") {
		t.Errorf("a terminal run must not be told to re-invoke:\n%s", body)
	}
	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 0 {
		t.Errorf("trigger entries = %d, want 0", n)
	}
	assertMergeAttemptedNothingWritten(t, sd)
}

// TestRebaseRunBranch_SuccessfulResolutionFallsIntoSharedTail: once the pass
// has pushed its merge commit the run branch CONTAINS the base, so re-invoking
// the verb takes the behind-probe short-circuit and still runs the shared
// re-park + audit + republish tail — which is what makes the
// await-then-re-invoke route the 202 advertises genuinely true.
func TestRebaseRunBranch_SuccessfulResolutionFallsIntoSharedTail(t *testing.T) {
	sd := seedRebaseRun(t, upToDateRebaseStub(), rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var got rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !got.AlreadyUpToDate {
		t.Error("want already_up_to_date on the post-resolution re-invocation")
	}
	if got.ConflictResolutionTriggered {
		t.Error("a short-circuited re-invocation must not report a conflict-resolution trigger")
	}
	if len(sd.stub.merges()) != 0 {
		t.Error("the behind-probe must short-circuit the merge once the branch contains the base")
	}
	if a := branchRebasedAudit(sd.au); a == nil {
		t.Error("the shared tail must still append branch_rebased")
	}
	if p := checkPublications(sd.creator); len(p) != 1 {
		t.Errorf("check publications = %v, want the audit-complete check re-posted at the resulting head", p)
	}
	if n := len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)); n != 0 {
		t.Errorf("trigger entries = %d, want 0 — a clean advance authorizes no pass", n)
	}
}

// TestRebaseRunBranch_MergeFailed: any non-conflict merge error → 502
// rebase_merge_failed. Rule (b) applies.
func TestRebaseRunBranch_MergeFailed(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeStatus = http.StatusInternalServerError
	stub.mergeBody = `{"message":"boom"}`
	sd := seedRebaseRun(t, stub, rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("rebase_merge_failed")) {
		t.Errorf("body missing rebase_merge_failed: %s", w.Body.String())
	}
	assertMergeAttemptedNothingWritten(t, sd)
}

// TestRebaseRunBranch_NoReviewStage: the commit-yourself shape (no separate
// review stage) — the merge, audit and republish still happen; the re-park is
// a tolerated no-op.
func TestRebaseRunBranch_NoReviewStage(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{noReviewStage: true})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if len(sd.stub.merges()) != 1 {
		t.Error("the merge did not happen on the no-review shape")
	}
	if branchRebasedAudit(sd.au) == nil {
		t.Error("branch_rebased audit not written on the no-review shape")
	}
	if transitionedTo(sd.rr, run.StageStatePending) {
		t.Error("a stage was re-parked despite there being no review stage")
	}
	var resp rebaseBranchResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.ReparkedReviewStageID != "" {
		t.Errorf("reparked_review_stage_id = %q, want empty", resp.ReparkedReviewStageID)
	}
}

// --- AUDITCOMPLETE SEQUENCE GUARD, both orderings ---

// TestRebaseRunBranch_AuditEntryPrecedesRepublish asserts the branch_rebased
// entry is APPENDED BEFORE the recompute/publish, so the recompute observes
// it. Ordering is read off the fake's own append/publish interleaving via a
// creator that snapshots the audit-entry count at publish time.
func TestRebaseRunBranch_AuditEntryPrecedesRepublish(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{noPublisher: true})
	seen := make(chan int, 4)
	creator := &orderingCheckCreator{au: sd.au, seen: seen}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      creator,
		Runs:        sd.rr,
		Artifacts:   sd.s.cfg.ArtifactRepo,
		Audit:       sd.au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	sd.s.auditCheckPublisher = pub

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	select {
	case n := <-seen:
		if n < 1 {
			t.Errorf("the recompute observed %d branch_rebased entries; the entry must be appended BEFORE the publish", n)
		}
	default:
		t.Fatal("no check run was published")
	}
}

// orderingCheckCreator records how many branch_rebased entries were already on
// the chain at the moment the Check Run was created.
type orderingCheckCreator struct {
	au   *auditFake
	seen chan int
}

func (c *orderingCheckCreator) CreateCheckRun(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, _ forge.CreateCheckRunParams) (*forge.CreateCheckRunResult, error) {
	c.seen <- len(auditEntries(c.au, CategoryBranchRebased))
	return &forge.CreateCheckRunResult{ID: 1}, nil
}

// TestRebaseRunBranch_LaterFixupPushRepublishesAtFixupHead is the second
// ordering: a fix-up push landing AFTER a rebase must republish at the FIX-UP
// head, not the rebase head — the rebase's head override applies to the rebase
// invocation only and must not pin later publications.
func TestRebaseRunBranch_LaterFixupPushRepublishesAtFixupHead(t *testing.T) {
	const fixupHead = "dddd444444444444444444444444444444444444"
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Fatalf("post-rebase publications = %v, want one at %q", got, rebaseNewHeadSHA)
	}

	// A fix-up push lands afterwards, reporting a NEW head.
	seedRunHeadEntry(sd.au, sd.runID, "fixup_pushed", fixupHead, 99)
	sd.s.recomputeAndPublishAuditComplete(context.Background(), sd.runID)

	pubs := checkPublications(sd.creator)
	if len(pubs) < 2 {
		t.Fatalf("publications = %v, want a second one after the fix-up push", pubs)
	}
	if last := pubs[len(pubs)-1]; last != fixupHead {
		t.Errorf("post-fixup publication head = %q, want the FIX-UP head %q (the rebase head must not pin later publications)",
			last, fixupHead)
	}
}

// --- CONDITION 3: the ADR-035 reported-head ledger ---

// TestRebaseRunBranch_LedgerAttributesTheMergeCommit is the executed anchor
// for the plan's highest-risk unknown. The merge commit this verb creates is
// authored by the App installation but appears in NO head-report audit
// category, so buildReportedHeadLedger would read it as FOREIGN and wedge the
// run this verb just un-wedged.
//
// It drives the REAL ledger recompute (ReverifyBranchLineage, which is what
// the merge reconciler calls) against the post-rebase branch state, rather
// than relying on the audit-complete publish as a proxy — the audit-complete
// recompute does NOT consult the ledger, so a publish assertion is structurally
// incapable of catching this and would have stayed GREEN. Deleting the
// writeRebaseLineageAttribution call turns this RED.
func TestRebaseRunBranch_LedgerAttributesTheMergeCommit(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	// The PR-open head is the run's only ledger member before the rebase.
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	// Move the stub to the post-rebase world: the branch tip IS the merge
	// commit, and a compare from the base ref enumerates both the run's own
	// commit and the merge commit.
	sd.stub.mu.Lock()
	sd.stub.headSHA = rebaseNewHeadSHA
	sd.stub.headSHASeq = nil
	sd.stub.behindCommits = []string{rebasePriorHeadSHA, rebaseNewHeadSHA}
	sd.stub.mu.Unlock()

	if !sd.s.ReverifyBranchLineage(context.Background(), sd.runID, 77) {
		t.Fatal("the ADR-035 ledger flagged the rebase merge commit as FOREIGN; " +
			"the verb would wedge the very run it un-wedged")
	}
}

// TestRebaseRunBranch_LedgerStillFlagsAnUnattributedForeignCommit is the
// fail-closed pair for the attribution above: attributing the merge commit
// must NOT launder an unrelated foreign commit. A commit neither reported nor
// attributed still violates.
func TestRebaseRunBranch_LedgerStillFlagsAnUnattributedForeignCommit(t *testing.T) {
	const trulyForeign = "eeee555555555555555555555555555555555555"
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	sd.stub.mu.Lock()
	sd.stub.headSHA = trulyForeign
	sd.stub.headSHASeq = nil
	sd.stub.behindCommits = []string{rebasePriorHeadSHA, rebaseNewHeadSHA, trulyForeign}
	sd.stub.mu.Unlock()

	if sd.s.ReverifyBranchLineage(context.Background(), sd.runID, 77) {
		t.Error("an UNattributed foreign commit must still violate; the rebase attribution must not launder it")
	}
}

// --- CONDITION 4: the rebase consumes no fix-up budget ---

// TestRebaseRunBranch_ConsumesNoFixupBudget is the blocking
// [rebase-does-not-consume-fixup-budget] criterion, decided from committed
// evidence rather than from reading the handler. It reads the run's stage list
// and the fix-up budget counter (the durable count of stage_fixup_triggered
// audit entries — there is no dedicated column, see run.FixupOptions) BEFORE
// and AFTER the call and asserts both unchanged.
func TestRebaseRunBranch_ConsumesNoFixupBudget(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})

	snapshot := func() ([]string, int) {
		stages, err := sd.rr.ListStagesForRun(context.Background(), sd.runID)
		if err != nil {
			t.Fatalf("list stages: %v", err)
		}
		out := make([]string, 0, len(stages))
		for _, st := range stages {
			out = append(out, fmt.Sprintf("%s/%s/%s", st.ID, st.Type, st.State))
		}
		return out, len(auditEntries(sd.au, CategoryStageFixupTriggered))
	}

	beforeStages, beforeFixups := snapshot()

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	afterStages, afterFixups := snapshot()
	if afterFixups != beforeFixups {
		t.Errorf("fix-up budget counter changed: %d → %d; the rebase must consume no fix-up budget",
			beforeFixups, afterFixups)
	}
	if len(afterStages) != len(beforeStages) {
		t.Fatalf("stage list length changed: %d → %d; the rebase must add no stage",
			len(beforeStages), len(afterStages))
	}
	for i := range beforeStages {
		if beforeStages[i] != afterStages[i] {
			t.Errorf("stage %d changed: %q → %q; the re-park must land back on the same state",
				i, beforeStages[i], afterStages[i])
		}
	}
}

// --- FULL-SPAN CROSS-BOUNDARY ---

// TestRebaseRunBranch_ToCheckPublication_EndToEnd is the ONE case spanning
// every layer: it serves s.Handler() on an httptest.Server, drives the real
// HTTP route with an operator token, and asserts in that one case:
//
//   - the response decodes with new_head_sha / merge_commit_sha /
//     mechanism_note populated;
//   - the recorded POST /merges body has base=<run branch>, head=<base ref>;
//   - a branch_rebased entry was persisted carrying prior_head_sha and
//     new_head_sha (CONDITION 6a);
//   - the sticky status comment was refreshed (CONDITION 6b);
//   - exactly one Check Run was published at the post-merge live head.
func TestRebaseRunBranch_ToCheckPublication_EndToEnd(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	notifier := &pageClassRecorder{}
	sd.s.issueNotifier = notifier

	srv := httptest.NewServer(sd.s.Handler())
	t.Cleanup(srv.Close)

	raw, _ := json.Marshal(rebaseBranchRequest{Reason: "base advanced under review", Confirm: true})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		srv.URL+"/v0/runs/"+sd.runID.String()+"/rebase-branch", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+sd.bearer)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", resp.StatusCode, string(bodyBytes))
	}
	var out rebaseBranchResponse
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.NewHeadSHA != rebaseNewHeadSHA || out.MergeCommitSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha/merge_commit_sha = %q/%q, want %q", out.NewHeadSHA, out.MergeCommitSHA, rebaseNewHeadSHA)
	}
	if !strings.Contains(out.MechanismNote, "merge commit") {
		t.Errorf("mechanism_note = %q", out.MechanismNote)
	}

	merges := sd.stub.merges()
	if len(merges) != 1 || merges[0].Base != rebaseBranchName || merges[0].Head != rebaseBaseRef {
		t.Fatalf("merge calls = %+v, want one with base=%q head=%q", merges, rebaseBranchName, rebaseBaseRef)
	}

	// CONDITION 6a: the branch_rebased audit record.
	a := branchRebasedAudit(sd.au)
	if a == nil {
		t.Fatal("no branch_rebased audit entry persisted")
	}
	if a.ActorKind == nil || *a.ActorKind != audit.ActorUser {
		t.Errorf("audit actor = %v, want user", a.ActorKind)
	}
	var payload struct {
		PriorHeadSHA    string `json:"prior_head_sha"`
		NewHeadSHA      string `json:"new_head_sha"`
		MergeCommitSHA  string `json:"merge_commit_sha"`
		BaseRef         string `json:"base_ref"`
		AlreadyUpToDate bool   `json:"already_up_to_date"`
		MechanismNote   string `json:"mechanism_note"`
	}
	if err := json.Unmarshal(a.Payload, &payload); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	if payload.PriorHeadSHA != rebasePriorHeadSHA || payload.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("audit payload heads = %q → %q, want %q → %q",
			payload.PriorHeadSHA, payload.NewHeadSHA, rebasePriorHeadSHA, rebaseNewHeadSHA)
	}
	if payload.BaseRef != rebaseBaseRef || payload.AlreadyUpToDate {
		t.Errorf("audit payload = %+v", payload)
	}
	if !strings.Contains(payload.MechanismNote, "merge commit") {
		t.Errorf("audit payload mechanism_note = %q", payload.MechanismNote)
	}

	// CONDITION 6b: the sticky status comment was refreshed.
	if n := len(notifier.status); n == 0 {
		t.Error("the status comment was not refreshed after the base advance")
	}

	// Exactly one Check Run, at the post-merge live head.
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at %q", got, rebaseNewHeadSHA)
	}
}

// --- POST-MERGE ATTRIBUTION RACE (fix-up pass 1, concerns 98e012bd + bf777c15) ---

// rebaseRacerSHA is a foreign commit pushed by someone else that lands in the
// window BETWEEN the merges POST and the post-merge PR re-read. It is not the
// commit this invocation created, and the ledger must keep saying so.
const rebaseRacerSHA = "dddd444444444444444444444444444444444444"

// attributedSHAs returns every sha admitted into the ADR-035 reported-head
// ledger by an operator_commit_vouched entry — read back as COMMITTED STATE
// rather than inferred from the response, because "was it attributed" is a
// question about what was persisted.
func attributedSHAs(au *auditFake) []string {
	var out []string
	for _, e := range auditEntries(au, CategoryOperatorCommitVouched) {
		var p struct {
			VouchedSHA string `json:"vouched_sha"`
		}
		if err := json.Unmarshal(e.Payload, &p); err == nil && p.VouchedSHA != "" {
			out = append(out, p.VouchedSHA)
		}
	}
	return out
}

// TestRebaseRunBranch_ConcurrentPushIntoPostMergeRead_IsNotAttributed is the
// PRIORITY 1 security control. The lease re-check runs only BEFORE the merge,
// so a foreign push landing between MergeBranch and the post-merge
// GetPullRequest becomes newHeadSHA. Attributing it would admit a commit this
// invocation did not create into the ADR-035 reported-head ledger — laundering
// exactly the foreign commit
// TestRebaseRunBranch_LedgerStillFlagsAnUnattributedForeignCommit exists to
// prove the ledger catches, and defeating the fail-closed property that makes
// reset-branch and vouch-commit meaningful.
//
// The race is seeded BY CONSTRUCTION, not by timing: the merges endpoint
// returns a known merge sha and the SUBSEQUENT PR read returns a DIFFERENT,
// unrelated sha. That is precisely the observable state a real concurrent push
// produces, and it is in-band detectable — a post-merge head that differs from
// the merge commit means something else landed.
//
// The assertions are committed-state read-backs, never error identity:
//
//  1. the ledger carries the merge commit and NOT the racer;
//  2. the REAL ReverifyBranchLineage recompute still flags the racer FOREIGN;
//  3. the response surfaces the divergence so the operator learns of it.
//
// COUNTERFACTUAL (recorded in the commit message): restoring the previous
// `for _, sha := range []string{mergeCommitSHA, newHeadSHA}` loop attributes
// the racer, ReverifyBranchLineage returns true, and assertions 1 and 2 both
// go RED.
func TestRebaseRunBranch_ConcurrentPushIntoPostMergeRead_IsNotAttributed(t *testing.T) {
	stub := cleanRebaseStub()
	// PR reads: 1 = handler head, 2 = lease re-check (still the prior head, so
	// the merge proceeds), 3 = the post-merge re-read, which now observes a
	// FOREIGN commit that raced in after the merge.
	stub.headSHASeq = []string{rebasePriorHeadSHA, rebasePriorHeadSHA, rebaseRacerSHA}
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the merge completed):\n%s", w.Code, w.Body.String())
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// Preconditions of the race, so a GREEN here can never be a mis-seeded stub.
	if resp.MergeCommitSHA != rebaseNewHeadSHA {
		t.Fatalf("merge_commit_sha = %q, want the merge this call created %q", resp.MergeCommitSHA, rebaseNewHeadSHA)
	}
	// Non-fatal since #4199: a third head must be REPORTED as the new head
	// (it supersedes the merge commit on the branch), and a classifier that
	// mistook it for lag would anchor on the merge commit instead — the
	// warning assertions below must still run to show that.
	if resp.NewHeadSHA != rebaseRacerSHA {
		t.Errorf("new_head_sha = %q, want the raced-in foreign head %q (a third head is a concurrent push, not read-after-write lag)",
			resp.NewHeadSHA, rebaseRacerSHA)
	}

	// (1) COMMITTED STATE: exactly the merge commit was attributed, and the
	// racer was not.
	got := attributedSHAs(sd.au)
	if len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s]: only the merge commit this invocation created has provable provenance",
			got, rebaseNewHeadSHA)
	}
	for _, sha := range got {
		if sha == rebaseRacerSHA {
			t.Errorf("the raced-in foreign commit %s was attributed as run-authored; that launders exactly the commit the ADR-035 ledger exists to catch",
				rebaseRacerSHA)
		}
	}

	// (3) The operator is TOLD a concurrent push landed — an unreported
	// divergence is the same silent-success defect as an unreported append
	// failure.
	if !strings.Contains(resp.LineageAttributionWarning, rebaseRacerSHA) {
		t.Errorf("lineage_attribution_warning must name the divergent head %q: %q",
			rebaseRacerSHA, resp.LineageAttributionWarning)
	}
	if !strings.Contains(resp.LineageAttributionWarning, "fishhawk_vouch_commit") {
		t.Errorf("lineage_attribution_warning must name fishhawk_vouch_commit as the verb that can admit a legitimate pushed commit: %q",
			resp.LineageAttributionWarning)
	}
	// #4199: a third head (neither the pre-merge head nor the merge commit) is
	// classified as a GENUINE concurrent push, and today's warning sentence is
	// shipped byte-identically.
	if resp.PostMergeHeadRead != postMergeHeadReadConcurrentPush {
		t.Errorf("post_merge_head_read = %q, want %q", resp.PostMergeHeadRead, postMergeHeadReadConcurrentPush)
	}
	wantWarning := "the base merge SUCCEEDED and its merge commit " + rebaseNewHeadSHA +
		" was attributed, but the post-merge head read back as " + rebaseRacerSHA +
		", which DIFFERS from it — a concurrent push landed after the merge. That head was deliberately NOT attributed: vouching a commit this invocation did not create would launder a foreign commit into the ADR-035 ledger. Review the pushed commit and, if it is legitimate, admit it with fishhawk_vouch_commit."
	if resp.LineageAttributionWarning != wantWarning {
		t.Errorf("lineage_attribution_warning drifted from today's concurrent-push sentence:\n got: %q\nwant: %q",
			resp.LineageAttributionWarning, wantWarning)
	}
	// The racer is still the published head (M is already superseded on the
	// branch), exactly as before #4199.
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseRacerSHA {
		t.Errorf("check publications = %v, want exactly one at the observed racer head %q", got, rebaseRacerSHA)
	}

	// (2) THE REAL RECOMPUTE, driven against the actual ledger builder rather
	// than a stub: with the racer on the branch tip the run must STILL be
	// flagged foreign.
	sd.stub.mu.Lock()
	sd.stub.headSHA = rebaseRacerSHA
	sd.stub.headSHASeq = nil
	sd.stub.behindCommits = []string{rebasePriorHeadSHA, rebaseNewHeadSHA, rebaseRacerSHA}
	sd.stub.mu.Unlock()
	if sd.s.ReverifyBranchLineage(context.Background(), sd.runID, 77) {
		t.Error("the ADR-035 ledger ACCEPTED a foreign commit that raced into the post-merge read; the rebase attribution laundered it")
	}
}

// TestRebaseRunBranch_AttributionAppendFails_WarnsAndNamesVouch is PRIORITY
// 2(a). The attribution write is load-bearing — without it the
// installation-authored merge commit sits in no head-report category and
// buildReportedHeadLedger flags it FOREIGN — so "best-effort with only a Warn
// log" made the handler able to return 200, publish fishhawk_audit_complete
// and leave the run wedged with the operator told nothing.
//
// The failure is injected in ISOLATION (appendErrCategory targets only
// operator_commit_vouched), so the branch_rebased entry still lands and the
// test discriminates an attribution failure from a blanket audit outage.
//
// COUNTERFACTUAL: deleting the append-error warning branch (returning the
// bare `warning` instead of `appendWarning`) turns the two response
// assertions RED.
func TestRebaseRunBranch_AttributionAppendFails_WarnsAndNamesVouch(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	sd.au.appendErrCategory = CategoryOperatorCommitVouched

	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the merge already completed; a refusal would misreport a durable write):\n%s",
			w.Code, w.Body.String())
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// The discriminator: the base advance itself IS recorded, so the warning
	// is about the attribution alone.
	if branchRebasedAudit(sd.au) == nil {
		t.Fatal("no branch_rebased entry — the injected failure is not isolated to the attribution append")
	}
	// COMMITTED STATE: nothing was admitted into the ledger.
	if got := attributedSHAs(sd.au); len(got) != 0 {
		t.Fatalf("attributed shas = %v, want none — the append was injected to fail", got)
	}

	if resp.LineageAttributionWarning == "" {
		t.Fatal("a 200 with NO lineage_attribution_warning reports a clean recovery while the run is wedged on the lineage check")
	}
	if !strings.Contains(resp.LineageAttributionWarning, "fishhawk_vouch_commit") {
		t.Errorf("the warning must name fishhawk_vouch_commit as the required step: %q", resp.LineageAttributionWarning)
	}
	if !strings.Contains(resp.LineageAttributionWarning, "will NOT repair") {
		t.Errorf("the warning must say re-invoking this verb will NOT repair the attribution — advertising a retry that cannot deliver is the defect this closes: %q",
			resp.LineageAttributionWarning)
	}
}

// TestRebaseRunBranch_NoAttributableSHA_ThroughReinvocation_NamesVouch is
// PRIORITY 2(b): the COMBINED degraded path, driven THROUGH the reinvocation
// the response used to advertise.
//
// Invocation 1 merges with an undecodable-201 (no merge sha) AND a failing
// post-merge re-read, so there is no sha to attribute at all. The old response
// directed the operator only to re-invoke this verb. Invocation 2 proves that
// instruction was FALSE: the behind-probe short-circuits, the
// already-contains-base arm deliberately attributes nothing, the check
// publishes — and the run is STILL un-attributed and STILL flagged foreign by
// the real recompute.
//
// So the contract asserted here is that invocation 1 says so up front and
// names fishhawk_vouch_commit.
//
// COUNTERFACTUAL: deleting the `mergeCommitSHA == "" && newHeadSHA == ""`
// nothing-attributable branch turns the invocation-1 warning assertions RED.
func TestRebaseRunBranch_NoAttributableSHA_ThroughReinvocation_NamesVouch(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeBody = `{"no_sha_here":true}`                                                // the benign undecodable 201
	stub.prStatusSeq = []int{http.StatusOK, http.StatusOK, http.StatusInternalServerError} // post-merge re-read fails
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	w1 := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance", Confirm: true}, withRebaseOperator)
	if w1.Code != http.StatusOK {
		t.Fatalf("invocation 1 status = %d, want 200:\n%s", w1.Code, w1.Body.String())
	}
	var r1 rebaseBranchResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &r1); err != nil {
		t.Fatalf("unmarshal 1: %v", err)
	}
	// Preconditions: neither sha is known, so nothing is attributable.
	if r1.MergeCommitSHA != "" || r1.NewHeadSHA != "" {
		t.Fatalf("invocation 1 merge_commit_sha/new_head_sha = %q/%q, want both empty — the combined degraded path is not seeded",
			r1.MergeCommitSHA, r1.NewHeadSHA)
	}
	if got := attributedSHAs(sd.au); len(got) != 0 {
		t.Fatalf("invocation 1 attributed %v, want nothing (no sha is known)", got)
	}
	if !strings.Contains(r1.LineageAttributionWarning, "fishhawk_vouch_commit") {
		t.Errorf("invocation 1 must name fishhawk_vouch_commit — re-invocation cannot repair this: %q",
			r1.LineageAttributionWarning)
	}
	if !strings.Contains(r1.LineageAttributionWarning, "will NOT repair") {
		t.Errorf("invocation 1 must state plainly that re-invoking this verb will NOT repair the attribution: %q",
			r1.LineageAttributionWarning)
	}

	// Move the world to the post-merge state and RE-INVOKE, exactly as an
	// operator following a bare "re-invoke to retry" instruction would.
	stub.mu.Lock()
	stub.behindCommits = nil
	stub.headSHA = rebaseNewHeadSHA
	stub.headSHASeq = nil
	stub.prStatusSeq = nil
	stub.mergeBody = ""
	stub.mu.Unlock()
	mergesAfterFirst := len(stub.merges())

	w2 := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "retry", Confirm: true}, withRebaseOperator)
	if w2.Code != http.StatusOK {
		t.Fatalf("invocation 2 status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var r2 rebaseBranchResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &r2); err != nil {
		t.Fatalf("unmarshal 2: %v", err)
	}
	if len(stub.merges()) != mergesAfterFirst || !r2.AlreadyUpToDate {
		t.Fatalf("invocation 2 merges %d→%d, already_up_to_date=%v; want no second merge and the short-circuit arm",
			mergesAfterFirst, len(stub.merges()), r2.AlreadyUpToDate)
	}

	// THE POINT, read back as committed state: the retry attributed NOTHING,
	// so invocation 1's warning was truthful and a bare "re-invoke this verb"
	// instruction would have been a false recovery contract.
	if got := attributedSHAs(sd.au); len(got) != 0 {
		t.Errorf("re-invocation attributed %v; the already-contains-base arm must attribute nothing, and if it ever does this test's premise must be revisited", got)
	}
	// THE REAL RECOMPUTE: the run is still wedged after the advertised retry.
	sd.stub.mu.Lock()
	sd.stub.behindCommits = []string{rebasePriorHeadSHA, rebaseNewHeadSHA}
	sd.stub.mu.Unlock()
	if sd.s.ReverifyBranchLineage(context.Background(), sd.runID, 77) {
		t.Error("the ledger accepted the un-attributed merge commit after re-invocation; " +
			"if that becomes true, invocation 1's fishhawk_vouch_commit instruction is no longer required and must be revisited")
	}
}

// --- ADR-090 / #4018: the merge-candidate verify producer ---

// seedMCVRebase seeds a rebase world whose workflow declares a verify command
// and whose audit fake stamps real append-order sequences, so trigger
// consumption behaves like the chain.
func seedMCVRebase(t *testing.T, stub *rebaseGitHub) *rebaseSeed {
	t.Helper()
	sd := seedRebaseRun(t, stub, rebaseOpts{verifySpec: mcvUndelegatedSpecYAML})
	sd.au.stampSequence = true
	return sd
}

// seedMCVRow appends a chain row for the seeded run in append order.
func seedMCVRow(sd *rebaseSeed, stageID *uuid.UUID, category string, payload any) {
	raw, _ := json.Marshal(payload)
	sd.au.mu.Lock()
	defer sd.au.mu.Unlock()
	sd.au.appended = append(sd.au.appended, audit.ChainAppendParams{
		RunID: sd.runID, StageID: stageID, Category: category, Payload: raw,
	})
}

func decodeRebase(t *testing.T, w *httptest.ResponseRecorder) rebaseBranchResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp rebaseBranchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return resp
}

func mcvTriggerPayloads(t *testing.T, au *auditFake) []mergeCandidateVerifyTrigger {
	t.Helper()
	var out []mergeCandidateVerifyTrigger
	for _, e := range auditEntries(au, CategoryStageMergeCandidateVerifyTriggered) {
		var p mergeCandidateVerifyTrigger
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode trigger: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// TestRebaseRunBranch_PerformedMergeTriggersMergeCandidateVerify: a performed
// base merge authorizes ONE verify-only pass anchored to the RE-READ new head
// (never the pre-merge head), cause base_advance, recorded under the operator,
// and the 200 names the re-opened stage and the dispatch/await next step.
func TestRebaseRunBranch_PerformedMergeTriggersMergeCandidateVerify(t *testing.T) {
	sd := seedMCVRebase(t, cleanRebaseStub())
	impl := crImplementStage(t, sd)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))

	triggers := mcvTriggerPayloads(t, sd.au)
	if len(triggers) != 1 {
		t.Fatalf("stage_merge_candidate_verify_triggered rows = %d, want 1", len(triggers))
	}
	tr := triggers[0]
	if tr.ExpectedHeadSHA != rebaseNewHeadSHA {
		t.Errorf("trigger expected_head_sha = %q, want the re-read new head %q", tr.ExpectedHeadSHA, rebaseNewHeadSHA)
	}
	if tr.Cause != mergeCandidateCauseBaseAdvance || tr.Branch != rebaseBranchName || tr.BaseRef != rebaseBaseRef {
		t.Errorf("trigger = %+v, want cause base_advance on %s/%s", tr, rebaseBranchName, rebaseBaseRef)
	}
	row := auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)[0]
	if row.ActorKind == nil || *row.ActorKind != audit.ActorUser || row.ActorSubject == nil || *row.ActorSubject == "" ||
		*row.ActorSubject == mergeCandidateSystemSubject {
		t.Errorf("trigger actor = %v/%v, want the operator (user kind)", row.ActorKind, row.ActorSubject)
	}
	if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyState != mergeCandidateStateInFlight {
		t.Errorf("response triggered/state = %v/%q, want true/in_flight", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyState)
	}
	if resp.MergeCandidateVerifyStageID != impl.ID.String() {
		t.Errorf("merge_candidate_verify_stage_id = %q, want %s", resp.MergeCandidateVerifyStageID, impl.ID)
	}
	for _, want := range []string{"fishhawk_dispatch_stage", "fishhawk_await_stage", "NOTHING"} {
		if !strings.Contains(resp.MergeCandidateVerifyNote, want) {
			t.Errorf("merge_candidate_verify_note must name %q: %q", want, resp.MergeCandidateVerifyNote)
		}
	}
	if impl.State != run.StageStatePending {
		t.Errorf("implement stage = %q, want pending (re-opened for the pass)", impl.State)
	}
	if branchRebasedAudit(sd.au) == nil {
		t.Error("the branch_rebased row must still be written")
	}
}

// TestRebaseRunBranch_NoVerifyCommandTriggersNothing: D4 — with no declared
// verify command a performed merge starts nothing and reports not_required.
func TestRebaseRunBranch_NoVerifyCommandTriggersNothing(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{verifySpec: mcvNoVerifySpecYAML})
	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Errorf("trigger rows = %d, want 0 (no verify command declared)", n)
	}
	if resp.MergeCandidateVerifyState != mergeCandidateStateNotRequired || resp.MergeCandidateVerifyTriggered {
		t.Errorf("state/triggered = %q/%v, want not_required/false", resp.MergeCandidateVerifyState, resp.MergeCandidateVerifyTriggered)
	}
}

// TestRebaseRunBranch_UnreadableNewHeadTriggersNothing: when the merge sha did
// not decode and every post-merge re-read fails there is no head to anchor a
// pass to, so nothing is triggered and the 200 names the re-invoke route. (A
// DECODED merge sha anchors the pass on the merge commit even when the re-read
// fails, #4199 — so the undecodable 201 is what keeps the head unknown here.)
func TestRebaseRunBranch_UnreadableNewHeadTriggersNothing(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeBody = `{"no_sha_here":true}` // the benign undecodable 201
	stub.prStatusSeq = []int{http.StatusOK, http.StatusOK, http.StatusInternalServerError}
	sd := seedMCVRebase(t, stub)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Errorf("trigger rows = %d, want 0 (no head could be read back)", n)
	}
	if resp.MergeCandidateVerifyTriggered {
		t.Error("merge_candidate_verify_triggered = true with an unknown head")
	}
	if !strings.Contains(resp.MergeCandidateVerifyRefusal, "fishhawk_rebase_run_branch") {
		t.Errorf("refusal must name the re-invoke route: %q", resp.MergeCandidateVerifyRefusal)
	}
}

// TestRebaseRunBranch_UpToDateReTriggersUnverifiedHead: an already-up-to-date
// invocation whose live head is a conflict-resolution push with no verdict
// re-triggers a pass for EXACTLY that head with cause conflict_resolution.
func TestRebaseRunBranch_UpToDateReTriggersUnverifiedHead(t *testing.T) {
	sd := seedMCVRebase(t, upToDateRebaseStub())
	impl := crImplementStage(t, sd)
	seedMCVRow(sd, &impl.ID, CategoryConflictResolutionPushed, map[string]any{"head_sha": rebaseNewHeadSHA})

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	triggers := mcvTriggerPayloads(t, sd.au)
	if len(triggers) != 1 {
		t.Fatalf("trigger rows = %d, want 1 (the unverified conflict-resolution head must be re-triggered)", len(triggers))
	}
	if triggers[0].ExpectedHeadSHA != rebaseNewHeadSHA || triggers[0].Cause != mergeCandidateCauseConflictResolution {
		t.Errorf("trigger = %+v, want head %s cause conflict_resolution", triggers[0], rebaseNewHeadSHA)
	}
	if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyStageID != impl.ID.String() {
		t.Errorf("response triggered/stage = %v/%q, want true/%s", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyStageID, impl.ID)
	}
}

// TestRebaseRunBranch_UpToDateTriggersPassForVouchedBaseMerge pins ADR-090 D8
// Amendment 1 (#4368) on the rebase producer: an already-up-to-date invocation
// whose live head H is an operator-VOUCHED merge of the base (the chain's
// runner-gated head P lacks base commits H carries) starts a verify-only pass
// for EXACTLY H with cause base_advance, read back as committed state. The D8
// operator edit (everything since P is branch-only) starts nothing.
// Counterfactual: replacing rule 4's classifyVouchedHead delegation with
// `return "", nil` reads the base merge not_required and appends no trigger →
// RED.
func TestRebaseRunBranch_UpToDateTriggersPassForVouchedBaseMerge(t *testing.T) {
	const gated = "dddd444444444444444444444444444444444444"
	const baseCommit = "eeee555555555555555555555555555555555555"
	seed := func(t *testing.T, sinceGated []string) (*rebaseSeed, *run.Stage) {
		t.Helper()
		stub := upToDateRebaseStub()
		stub.compareByPair = map[string][]string{
			gated + "..." + rebaseNewHeadSHA:         sinceGated,
			rebaseBaseRef + "..." + rebaseNewHeadSHA: {gated, rebaseNewHeadSHA},
		}
		sd := seedMCVRebase(t, stub)
		impl := crImplementStage(t, sd)
		seedMCVRow(sd, nil, "pull_request_opened", map[string]any{"head_sha": gated})
		seedMCVRow(sd, nil, CategoryOperatorCommitVouched, map[string]any{lineageVouchedSHAField: rebaseNewHeadSHA})
		return sd, impl
	}

	t.Run("vouched base merge triggers a base_advance pass", func(t *testing.T) {
		sd, impl := seed(t, []string{baseCommit, rebaseNewHeadSHA})
		resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
			rebaseBranchRequest{Confirm: true}, withRebaseOperator))

		if resp.MergeCandidateVerifyState != mergeCandidateStateInFlight || !resp.MergeCandidateVerifyTriggered {
			t.Errorf("state/triggered = %q/%v, want in_flight/true", resp.MergeCandidateVerifyState, resp.MergeCandidateVerifyTriggered)
		}
		triggers := mcvTriggerPayloads(t, sd.au)
		if len(triggers) != 1 {
			t.Fatalf("trigger rows = %d, want 1 (the vouched base merge must be verified)", len(triggers))
		}
		tr := triggers[0]
		if tr.ExpectedHeadSHA != rebaseNewHeadSHA || tr.Cause != mergeCandidateCauseBaseAdvance ||
			tr.Branch != rebaseBranchName || tr.BaseRef != rebaseBaseRef {
			t.Errorf("trigger = %+v, want head %s cause base_advance branch %s base %s",
				tr, rebaseNewHeadSHA, rebaseBranchName, rebaseBaseRef)
		}
		if impl.State != run.StageStatePending {
			t.Errorf("implement stage = %q, want pending (re-opened for the pass)", impl.State)
		}
	})

	t.Run("D8 operator edit triggers nothing", func(t *testing.T) {
		sd, impl := seed(t, []string{rebaseNewHeadSHA})
		resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
			rebaseBranchRequest{Confirm: true}, withRebaseOperator))

		if resp.MergeCandidateVerifyState != mergeCandidateStateNotRequired || resp.MergeCandidateVerifyTriggered {
			t.Errorf("state/triggered = %q/%v, want not_required/false", resp.MergeCandidateVerifyState, resp.MergeCandidateVerifyTriggered)
		}
		if n := len(mcvTriggerPayloads(t, sd.au)); n != 0 {
			t.Errorf("trigger rows = %d, want 0", n)
		}
		if impl.State != run.StageStateSucceeded {
			t.Errorf("implement stage = %q, want succeeded (no re-open)", impl.State)
		}
	})
}

// TestRebaseRunBranch_UpToDateSettledHeadTriggersNothing: a passed verdict, a
// live pass, or a head needing nothing starts no new pass.
func TestRebaseRunBranch_UpToDateSettledHeadTriggersNothing(t *testing.T) {
	cases := []struct {
		name      string
		seed      func(sd *rebaseSeed, impl *run.Stage)
		wantState string
		wantStage bool
	}{
		{"passed", func(sd *rebaseSeed, impl *run.Stage) {
			seedMCVRow(sd, &impl.ID, CategoryConflictResolutionPushed, map[string]any{"head_sha": rebaseNewHeadSHA})
			seedMCVRow(sd, &impl.ID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
				HeadSHA: rebaseNewHeadSHA, Cause: mergeCandidateCauseConflictResolution, VerifyCommand: mcvCommand,
				Result: mergeCandidateResultPassed, OutputUntrusted: true})
		}, mergeCandidateStatePassed, false},
		{"in_flight", func(sd *rebaseSeed, impl *run.Stage) {
			seedMCVRow(sd, &impl.ID, CategoryConflictResolutionPushed, map[string]any{"head_sha": rebaseNewHeadSHA})
			seedMCVRow(sd, &impl.ID, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
				Branch: rebaseBranchName, BaseRef: rebaseBaseRef, ExpectedHeadSHA: rebaseNewHeadSHA,
				Cause: mergeCandidateCauseConflictResolution, VerifyCommand: mcvCommand})
		}, mergeCandidateStateInFlight, true},
		{"runner_gated", func(sd *rebaseSeed, impl *run.Stage) {
			seedMCVRow(sd, &impl.ID, "fixup_pushed", map[string]any{"head_sha": rebaseNewHeadSHA})
		}, mergeCandidateStateNotRequired, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			impl := crImplementStage(t, sd)
			tc.seed(sd, impl)
			before := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered))

			resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
				rebaseBranchRequest{Confirm: true}, withRebaseOperator))
			if after := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); after != before {
				t.Errorf("trigger rows %d → %d, want unchanged", before, after)
			}
			if resp.MergeCandidateVerifyTriggered {
				t.Error("merge_candidate_verify_triggered = true, want false")
			}
			if resp.MergeCandidateVerifyState != tc.wantState {
				t.Errorf("state = %q, want %q", resp.MergeCandidateVerifyState, tc.wantState)
			}
			if got := resp.MergeCandidateVerifyStageID != ""; got != tc.wantStage {
				t.Errorf("stage id = %q, want present=%v", resp.MergeCandidateVerifyStageID, tc.wantStage)
			}
			if impl.State != run.StageStateSucceeded {
				t.Errorf("implement stage = %q, want succeeded (no re-open)", impl.State)
			}
		})
	}
}

// TestRebaseRunBranch_UpToDateStateReadErrorTriggersNothing: an unreadable
// merge-candidate chain is never read as "nothing required" — the 200 names
// the read failure and no pass is started on an uncertain state.
func TestRebaseRunBranch_UpToDateStateReadErrorTriggersNothing(t *testing.T) {
	sd := seedMCVRebase(t, upToDateRebaseStub())
	impl := crImplementStage(t, sd)
	seedMCVRow(sd, &impl.ID, CategoryConflictResolutionPushed, map[string]any{"head_sha": rebaseNewHeadSHA})
	sd.au.listByCategoryErrCategory = CategoryMergeCandidateVerified

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Errorf("trigger rows = %d, want 0 on an unreadable chain", n)
	}
	if !strings.Contains(resp.MergeCandidateVerifyRefusal, "could not be read") {
		t.Errorf("refusal must name the read failure: %q", resp.MergeCandidateVerifyRefusal)
	}
	if resp.MergeCandidateVerifyState != "" {
		t.Errorf("state = %q, want empty (undecided)", resp.MergeCandidateVerifyState)
	}
}

// TestRebaseRunBranch_MergeCandidatePassCannotStartStill200: a pass that
// cannot start never fails the rebase — the 200 carries the refusal, the
// branch_rebased row is written, and no trigger is appended.
func TestRebaseRunBranch_MergeCandidatePassCannotStartStill200(t *testing.T) {
	sd := seedMCVRebase(t, cleanRebaseStub())
	impl := crImplementStage(t, sd)
	impl.State = run.StageStateRunning // not parked at its gate

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Errorf("trigger rows = %d, want 0", n)
	}
	if resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyRefusal == "" {
		t.Errorf("triggered/refusal = %v/%q, want false and a named refusal", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyRefusal)
	}
	if resp.MergeCandidateVerifyState != mergeCandidateStateUnverified {
		t.Errorf("state = %q, want unverified", resp.MergeCandidateVerifyState)
	}
	if branchRebasedAudit(sd.au) == nil {
		t.Error("the branch_rebased row must be written even when the pass cannot start")
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want %q", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
}

// --- #4199: the post-merge read-after-write lag ---

// laggingRebaseStub is the BEHIND stub whose post-merge PR reads keep
// returning the PRE-merge head forever while the merges endpoint decodes the
// merge commit rebaseNewHeadSHA — the forge read-after-write lag every
// recorded #4199 incident showed.
func laggingRebaseStub() *rebaseGitHub {
	stub := cleanRebaseStub()
	stub.headSHASeq = []string{rebasePriorHeadSHA}
	return stub
}

// branchRebasedPayload decodes the branch_rebased row's #4199 fields and the
// ADR-112 R1(a)(ii) advance-integrity keys (CleanVerified a pointer, so an
// absent key is distinguishable from false).
type branchRebasedPayload struct {
	BaseTipSHA               string `json:"base_tip_sha"`
	CleanVerified            *bool  `json:"clean_verified"`
	NewHeadSHA               string `json:"new_head_sha"`
	MergeCommitSHA           string `json:"merge_commit_sha"`
	PostMergeHeadRead        string `json:"post_merge_head_read"`
	PostMergeObservedHeadSHA string `json:"post_merge_observed_head_sha"`
	PostMergeReadAttempts    int    `json:"post_merge_read_attempts"`
}

func decodeBranchRebased(t *testing.T, au *auditFake) branchRebasedPayload {
	t.Helper()
	a := branchRebasedAudit(au)
	if a == nil {
		t.Fatal("no branch_rebased audit entry")
	}
	var p branchRebasedPayload
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		t.Fatalf("decode branch_rebased payload: %v", err)
	}
	return p
}

func prCalls(stub *rebaseGitHub) int {
	stub.mu.Lock()
	defer stub.mu.Unlock()
	return stub.prCallCount
}

// TestRebaseRunBranch_LaggingPostMergeReadConverges: post-merge reads 1-2
// return the pre-merge head and read 3 returns the merge commit. The bounded
// re-read converges, so there is NO concurrent-push warning, and exactly the
// merge commit is attributed and published.
func TestRebaseRunBranch_LaggingPostMergeReadConverges(t *testing.T) {
	stub := cleanRebaseStub()
	// PR reads: 1 = handler head, 2 = lease re-check, 3-4 = lagging
	// post-merge reads, 5 = the converged read.
	stub.headSHASeq = []string{rebasePriorHeadSHA, rebasePriorHeadSHA, rebasePriorHeadSHA, rebasePriorHeadSHA, rebaseNewHeadSHA}
	sd := seedRebaseRun(t, stub, rebaseOpts{})

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if resp.PostMergeHeadRead != postMergeHeadReadConverged {
		t.Errorf("post_merge_head_read = %q, want %q", resp.PostMergeHeadRead, postMergeHeadReadConverged)
	}
	if resp.LineageAttributionWarning != "" {
		t.Errorf("lineage_attribution_warning = %q, want empty — a lagging read that converges is not a concurrent push", resp.LineageAttributionWarning)
	}
	if resp.PostMergeHeadReadNote != "" {
		t.Errorf("post_merge_head_read_note = %q, want empty on convergence", resp.PostMergeHeadReadNote)
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the merge commit %q", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	if got := attributedSHAs(sd.au); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s]", got, rebaseNewHeadSHA)
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at %q", got, rebaseNewHeadSHA)
	}
	if n := prCalls(stub); n != 5 {
		t.Errorf("GET /pulls calls = %d, want 5 (head read, lease re-check, two lagging reads, the converged read)", n)
	}
}

// TestRebaseRunBranch_PersistentPostMergeLag_ReportsReadAfterWriteLag: the
// post-merge reads NEVER leave the pre-merge head while the merges endpoint
// decoded M. The verb must classify read_after_write_lag (not a concurrent
// push), anchor every downstream surface on M, and never publish at the stale
// pre-merge head — the seeded pull_request_opened entry at that head makes a
// stale publication observable.
func TestRebaseRunBranch_PersistentPostMergeLag_ReportsReadAfterWriteLag(t *testing.T) {
	sd := seedRebaseRun(t, laggingRebaseStub(), rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if resp.PostMergeHeadRead != postMergeHeadReadReadAfterWriteLag {
		t.Errorf("post_merge_head_read = %q, want %q", resp.PostMergeHeadRead, postMergeHeadReadReadAfterWriteLag)
	}
	for _, want := range []string{"read_after_write_lag", rebaseNewHeadSHA, rebasePriorHeadSHA, "NOT a concurrent push"} {
		if !strings.Contains(resp.PostMergeHeadReadNote, want) {
			t.Errorf("post_merge_head_read_note must contain %q: %q", want, resp.PostMergeHeadReadNote)
		}
	}
	if resp.LineageAttributionWarning != "" {
		t.Errorf("lineage_attribution_warning = %q, want empty — read-after-write lag is NOT a concurrent push", resp.LineageAttributionWarning)
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the decoded merge commit %q (never the stale pre-merge head)", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	if !resp.AuditCheckRepublished || resp.AuditCheckRepublishWarning != "" {
		t.Errorf("republished/warning = %v/%q, want true/empty", resp.AuditCheckRepublished, resp.AuditCheckRepublishWarning)
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at the merge commit %q and none at the pre-merge head %q",
			got, rebaseNewHeadSHA, rebasePriorHeadSHA)
	}
	if got := attributedSHAs(sd.au); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s]", got, rebaseNewHeadSHA)
	}
	p := decodeBranchRebased(t, sd.au)
	if p.NewHeadSHA != rebaseNewHeadSHA || p.PostMergeHeadRead != postMergeHeadReadReadAfterWriteLag {
		t.Errorf("branch_rebased new_head_sha/post_merge_head_read = %q/%q, want %q/%q",
			p.NewHeadSHA, p.PostMergeHeadRead, rebaseNewHeadSHA, postMergeHeadReadReadAfterWriteLag)
	}
	if p.PostMergeObservedHeadSHA != rebasePriorHeadSHA {
		t.Errorf("branch_rebased post_merge_observed_head_sha = %q, want the lagging read %q", p.PostMergeObservedHeadSHA, rebasePriorHeadSHA)
	}
	if want := 1 + len(testPostMergeHeadReadBackoff()); p.PostMergeReadAttempts != want {
		t.Errorf("branch_rebased post_merge_read_attempts = %d, want %d", p.PostMergeReadAttempts, want)
	}
}

// TestRebaseRunBranch_PostMergeLagAnchorsMergeCandidateTriggerOnMergeCommit is
// the point of #4199: under persistent read-after-write lag the ADR-090
// merge-candidate trigger AND the branch_rebased row must anchor on the merge
// commit M the merges endpoint decoded. Anchored on the lagging read-back they
// carry the PRE-merge head, and every performed-merge pass settles head_moved.
func TestRebaseRunBranch_PostMergeLagAnchorsMergeCandidateTriggerOnMergeCommit(t *testing.T) {
	sd := seedMCVRebase(t, laggingRebaseStub())
	impl := crImplementStage(t, sd)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	triggers := mcvTriggerPayloads(t, sd.au)
	if len(triggers) != 1 {
		t.Fatalf("stage_merge_candidate_verify_triggered rows = %d, want 1", len(triggers))
	}
	if triggers[0].ExpectedHeadSHA != rebaseNewHeadSHA {
		t.Errorf("trigger expected_head_sha = %q, want the merge commit %q (the pre-merge head is %q)",
			triggers[0].ExpectedHeadSHA, rebaseNewHeadSHA, rebasePriorHeadSHA)
	}
	if p := decodeBranchRebased(t, sd.au); p.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("branch_rebased new_head_sha = %q, want the merge commit %q", p.NewHeadSHA, rebaseNewHeadSHA)
	}
	if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyStageID != impl.ID.String() {
		t.Errorf("response triggered/stage = %v/%q, want true/%s", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyStageID, impl.ID)
	}
}

// TestRebaseRunBranch_PostMergeReadIsBounded: a post-merge read that never
// converges stops after exactly one initial read plus len(backoff) re-reads.
func TestRebaseRunBranch_PostMergeReadIsBounded(t *testing.T) {
	stub := laggingRebaseStub()
	sd := seedRebaseRun(t, stub, rebaseOpts{})

	decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	// 2 = the handler head read + the lease re-check.
	if got, want := prCalls(stub), 2+1+len(testPostMergeHeadReadBackoff()); got != want {
		t.Errorf("GET /pulls calls = %d, want exactly %d", got, want)
	}
}

// TestRebaseRunBranch_PostMergeReadUnreadable_AnchorsOnMergeCommit: with a
// DECODED merge commit and every post-merge read failing, the merge commit is
// the head the forge reported creating, so the check is published there and
// nothing is skipped — the pre-merge head (seeded, so a fallback is
// observable) is never used.
func TestRebaseRunBranch_PostMergeReadUnreadable_AnchorsOnMergeCommit(t *testing.T) {
	stub := cleanRebaseStub()
	stub.prStatusSeq = []int{http.StatusOK, http.StatusOK, http.StatusInternalServerError}
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if resp.PostMergeHeadRead != postMergeHeadReadUnreadable {
		t.Errorf("post_merge_head_read = %q, want %q", resp.PostMergeHeadRead, postMergeHeadReadUnreadable)
	}
	if !strings.Contains(resp.PostMergeHeadReadNote, "divergence could not be checked") {
		t.Errorf("post_merge_head_read_note must say divergence could not be checked: %q", resp.PostMergeHeadReadNote)
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the decoded merge commit %q", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want exactly one at the merge commit %q", got, rebaseNewHeadSHA)
	}
	if resp.LineageAttributionWarning != "" {
		t.Errorf("lineage_attribution_warning = %q, want empty", resp.LineageAttributionWarning)
	}
	if got := attributedSHAs(sd.au); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s]", got, rebaseNewHeadSHA)
	}
}

// TestRebaseRunBranch_UndecodableMergeSHA_StaleReadIsNotAccepted: with NO
// decoded merge sha and every post-merge read stuck at the pre-merge head, the
// stale read must NOT become the new head: nothing is published, attributed or
// triggered at the pre-merge head (seeded, so a stale publication is
// observable), and the warnings name the retry and fishhawk_vouch_commit.
func TestRebaseRunBranch_UndecodableMergeSHA_StaleReadIsNotAccepted(t *testing.T) {
	stub := laggingRebaseStub()
	stub.mergeBody = `{"no_sha_here":true}` // the benign undecodable 201
	sd := seedMCVRebase(t, stub)
	crImplementStage(t, sd)
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if resp.NewHeadSHA != "" {
		t.Errorf("new_head_sha = %q, want empty — a read stuck at the pre-merge head is not the new head", resp.NewHeadSHA)
	}
	if resp.PostMergeHeadRead != postMergeHeadReadReadAfterWriteLag {
		t.Errorf("post_merge_head_read = %q, want %q", resp.PostMergeHeadRead, postMergeHeadReadReadAfterWriteLag)
	}
	if pubs := checkPublications(sd.creator); len(pubs) != 0 {
		t.Errorf("check publications = %v, want NONE (the only readable head is the stale pre-merge %q)", pubs, rebasePriorHeadSHA)
	}
	if got := attributedSHAs(sd.au); len(got) != 0 {
		t.Errorf("attributed shas = %v, want nothing", got)
	}
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != 0 {
		t.Errorf("trigger rows = %d, want 0 (no pass may be anchored on the pre-merge head)", n)
	}
	if !strings.Contains(resp.LineageAttributionWarning, "fishhawk_vouch_commit") {
		t.Errorf("lineage_attribution_warning must name fishhawk_vouch_commit: %q", resp.LineageAttributionWarning)
	}
	if !strings.Contains(resp.AuditCheckRepublishWarning, "read-after-write lag") ||
		!strings.Contains(resp.AuditCheckRepublishWarning, "fishhawk_rebase_run_branch") {
		t.Errorf("republish warning must name the lag and the re-invoke retry: %q", resp.AuditCheckRepublishWarning)
	}
	if !strings.Contains(resp.PostMergeHeadReadNote, "unresolved") {
		t.Errorf("post_merge_head_read_note must say the head is unresolved: %q", resp.PostMergeHeadReadNote)
	}
}

// ctxHonouringAudit is the rebase world's audit fake with one change: an
// append on a cancelled or expired context fails the way the real pgx-backed
// chain does, so a write issued on a dead request context is observable.
type ctxHonouringAudit struct{ *auditFake }

func (a ctxHonouringAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return a.auditFake.AppendChained(ctx, p)
}

// TestRebaseRunBranch_CallerCancelDuringPostMergeRead_StillRecordsTheMerge:
// the MCP client's 30s timeout can cancel the request while the bounded
// post-merge re-read runs. The merge has already landed, so the shared tail
// must still record it: the branch_rebased row, the lineage attribution of
// the merge commit and the merge-candidate trigger all anchored on M. On the
// request context every one of those appends fails AFTER the
// installation-authored merge landed, leaving it unattributed (FOREIGN).
func TestRebaseRunBranch_CallerCancelDuringPostMergeRead_StillRecordsTheMerge(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stub := laggingRebaseStub()
	// PR reads: 1 = handler head, 2 = lease re-check, 3 = the first
	// post-merge read — the caller gives up there.
	stub.onPRCall = func(n int) {
		if n == 3 {
			cancel()
		}
	}
	sd := seedMCVRebase(t, stub)
	sd.s.cfg.AuditRepo = ctxHonouringAudit{sd.au}
	crImplementStage(t, sd)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true},
		func(req *http.Request) *http.Request { return withRebaseOperator(req.WithContext(ctx)) }))

	// Precondition: the cancellation reached the handler — the re-read
	// stopped after its first read instead of running the full schedule.
	if n := prCalls(stub); n != 3 {
		t.Fatalf("GET /pulls calls = %d, want 3 — the request cancel must stop the post-merge re-read, or this test proves nothing", n)
	}
	if ctx.Err() == nil {
		t.Fatal("request context was never cancelled")
	}
	if resp.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("new_head_sha = %q, want the decoded merge commit %q", resp.NewHeadSHA, rebaseNewHeadSHA)
	}
	if got := attributedSHAs(sd.au); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s] — a cancelled caller must not strand the merge unattributed", got, rebaseNewHeadSHA)
	}
	if resp.LineageAttributionWarning != "" {
		t.Errorf("lineage_attribution_warning = %q, want empty", resp.LineageAttributionWarning)
	}
	if triggers := mcvTriggerPayloads(t, sd.au); len(triggers) != 1 || triggers[0].ExpectedHeadSHA != rebaseNewHeadSHA {
		t.Errorf("merge-candidate triggers = %+v, want exactly one anchored on %q", triggers, rebaseNewHeadSHA)
	}
	if p := decodeBranchRebased(t, sd.au); p.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("branch_rebased new_head_sha = %q, want the merge commit %q", p.NewHeadSHA, rebaseNewHeadSHA)
	}
}

// --- ADR-092 / #4200: the actor-parameterized advanceRunBranch core ---

// normalizeRebasePayload rewrites the per-seed ids in an appended payload to
// stable placeholders so a payload can be compared against a golden literal.
func normalizeRebasePayload(sd *rebaseSeed, raw []byte) string {
	out := strings.ReplaceAll(string(raw), sd.runID.String(), "<run>")
	if sd.review != nil {
		out = strings.ReplaceAll(out, sd.review.ID.String(), "<review>")
	}
	return out
}

// Golden payloads of the OPERATOR verb's branch_rebased and lineage
// attribution rows on the clean-merge path. Captured against the pre-#4200
// handler (the inline implementation) and asserted against the extracted core,
// so the extraction is pinned BYTE-FOR-BYTE on the audit chain, not only on
// the fields individual tests happen to read.
const (
	goldenOperatorBranchRebasedPayload = `{"already_up_to_date":false,"base_ref":"main","base_tip_sha":"f0f0777777777777777777777777777777777777","branch":"fishhawk/run/rebase-abc","clean_verified":true,"mechanism_note":"fishhawk_rebase_run_branch merges the declared base INTO the run branch server-side, leaving a merge commit; this is not a literal rebase and does not produce linear history.","merge_commit_sha":"bbbb222222222222222222222222222222222222","new_head_sha":"bbbb222222222222222222222222222222222222","post_merge_head_read":"converged","post_merge_observed_head_sha":"bbbb222222222222222222222222222222222222","post_merge_read_attempts":1,"pr_number":77,"prior_head_sha":"aaaa111111111111111111111111111111111111","reason":"advance onto main","reparked_review_stage_id":"<review>","run_id":"<run>"}`
	goldenOperatorVouchPayload         = `{"reason":"fishhawk_rebase_run_branch advanced fishhawk/run/rebase-abc onto main; this commit was created by the App installation on the operator's authorization (ADR-035 sole writer), not by a foreign pusher","run_id":"<run>","vouched_sha":"bbbb222222222222222222222222222222222222"}`
)

// derefActorKind / derefString render an optional audit actor field for a
// failure message.
func derefActorKind(k *audit.ActorKind) string {
	if k == nil {
		return "<nil>"
	}
	return string(*k)
}

func derefString(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// TestRebaseRunBranch_OperatorAuditPayloadsAreByteIdentical pins the
// operator verb's branch_rebased and operator_commit_vouched rows — payload
// bytes AND actor — so moving the writers off *http.Request onto ctx + actor
// cannot drift what the verb records.
func TestRebaseRunBranch_OperatorAuditPayloadsAreByteIdentical(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	w := postRebaseBranch(t, sd.s, sd.runID,
		rebaseBranchRequest{Reason: "advance onto main", Confirm: true}, withRebaseOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		category, golden string
	}{
		{CategoryBranchRebased, goldenOperatorBranchRebasedPayload},
		{CategoryOperatorCommitVouched, goldenOperatorVouchPayload},
	} {
		rows := auditEntries(sd.au, tc.category)
		if len(rows) != 1 {
			t.Fatalf("%s rows = %d, want 1", tc.category, len(rows))
		}
		if got := normalizeRebasePayload(sd, rows[0].Payload); got != tc.golden {
			t.Errorf("%s payload drifted:\n got  %s\n want %s", tc.category, got, tc.golden)
		}
		if rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorUser ||
			rows[0].ActorSubject == nil || *rows[0].ActorSubject != "github:ops" {
			t.Errorf("%s actor = %s/%q, want user/github:ops", tc.category,
				derefActorKind(rows[0].ActorKind), derefString(rows[0].ActorSubject))
		}
	}
}

// TestAdvanceRunBranch_SystemActorRecordsSystemProvenance drives the
// extracted core the way the ADR-092 merge-candidate queue will — no request,
// no identity on the context, the SYSTEM actor — and asserts it performs the
// same base merge as the verb and records it under system provenance:
// branch_rebased AND the operator_commit_vouched lineage attribution carry
// actor_kind system / subject system:merge-candidate-verify (never the
// "anonymous" a context-derived identity would yield), the attribution does
// not claim an operator authorization, and the REAL ADR-035 ledger recompute
// admits the merge commit under that actor (so addVouchedSHAs does not filter
// vouches by actor kind).
func TestAdvanceRunBranch_SystemActorRecordsSystemProvenance(t *testing.T) {
	sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
	seedRunHeadEntry(sd.au, sd.runID, "pull_request_opened", rebasePriorHeadSHA, 1)

	out, refusal := sd.s.advanceRunBranch(context.Background(), sd.rr.getRuns[sd.runID],
		mergeCandidateSystemActor(), "merge-candidate queue admission")
	if refusal != nil {
		t.Fatalf("refusal = %+v, want an outcome", refusal)
	}
	if !out.MergePerformed || out.AlreadyUpToDate || out.NewHeadSHA != rebaseNewHeadSHA ||
		out.MergeCommitSHA != rebaseNewHeadSHA || out.PriorHeadSHA != rebasePriorHeadSHA {
		t.Errorf("outcome = %+v, want a performed merge %s -> %s", out, rebasePriorHeadSHA, rebaseNewHeadSHA)
	}
	if out.TailDeadline.IsZero() {
		t.Error("TailDeadline is zero on a performed merge; the caller's post-merge work would run unbounded on its own context")
	}
	if m := sd.stub.merges(); len(m) != 1 || m[0].Base != rebaseBranchName || m[0].Head != rebaseBaseRef {
		t.Errorf("merge POSTs = %+v, want exactly one merging %s INTO %s", m, rebaseBaseRef, rebaseBranchName)
	}
	if out.ReparkedReviewStageID != sd.review.ID.String() {
		t.Errorf("reparked = %q, want the review gate %s", out.ReparkedReviewStageID, sd.review.ID)
	}
	if got := checkPublications(sd.creator); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("check publications = %v, want [%s]", got, rebaseNewHeadSHA)
	}

	for _, category := range []string{CategoryBranchRebased, CategoryOperatorCommitVouched} {
		rows := auditEntries(sd.au, category)
		if len(rows) != 1 {
			t.Fatalf("%s rows = %d, want 1", category, len(rows))
		}
		if rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorSystem {
			t.Errorf("%s actor_kind = %s, want system", category, derefActorKind(rows[0].ActorKind))
		}
		if rows[0].ActorSubject == nil || *rows[0].ActorSubject != mergeCandidateSystemSubject {
			t.Errorf("%s actor_subject = %q, want %q", category, derefString(rows[0].ActorSubject), mergeCandidateSystemSubject)
		}
	}
	if p := decodeBranchRebased(t, sd.au); p.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("branch_rebased new_head_sha = %q, want %q", p.NewHeadSHA, rebaseNewHeadSHA)
	}
	var br map[string]any
	_ = json.Unmarshal(auditEntries(sd.au, CategoryBranchRebased)[0].Payload, &br)
	if br["reason"] != "merge-candidate queue admission" {
		t.Errorf("branch_rebased reason = %v, want the caller's reason", br["reason"])
	}
	var vouch map[string]any
	_ = json.Unmarshal(auditEntries(sd.au, CategoryOperatorCommitVouched)[0].Payload, &vouch)
	reason, _ := vouch["reason"].(string)
	if strings.Contains(reason, "operator's authorization") || !strings.Contains(reason, "merge-candidate queue (ADR-092)") {
		t.Errorf("attribution reason = %q, want the system auto-advance wording, never an operator authorization", reason)
	}
	if got := attributedSHAs(sd.au); len(got) != 1 || got[0] != rebaseNewHeadSHA {
		t.Errorf("attributed shas = %v, want exactly [%s]", got, rebaseNewHeadSHA)
	}

	// The post-advance world: the branch tip IS the merge commit.
	sd.stub.mu.Lock()
	sd.stub.headSHA = rebaseNewHeadSHA
	sd.stub.headSHASeq = nil
	sd.stub.behindCommits = []string{rebasePriorHeadSHA, rebaseNewHeadSHA}
	sd.stub.mu.Unlock()
	if !sd.s.ReverifyBranchLineage(context.Background(), sd.runID, 77) {
		t.Fatal("the ADR-035 ledger flagged the system auto-advance merge commit as FOREIGN")
	}
}

// TestAdvanceRunBranch_UpToDateAttributesNothing: the already-contains-base
// arm through the core performs no merge, attributes nothing, sets no tail
// deadline, and still records branch_rebased under the supplied actor.
func TestAdvanceRunBranch_UpToDateAttributesNothing(t *testing.T) {
	sd := seedRebaseRun(t, upToDateRebaseStub(), rebaseOpts{})
	out, refusal := sd.s.advanceRunBranch(context.Background(), sd.rr.getRuns[sd.runID],
		mergeCandidateSystemActor(), "")
	if refusal != nil {
		t.Fatalf("refusal = %+v, want an outcome", refusal)
	}
	if !out.AlreadyUpToDate || out.MergePerformed || !out.TailDeadline.IsZero() || out.NewHeadSHA != rebaseNewHeadSHA {
		t.Errorf("outcome = %+v, want already-up-to-date at %s with no merge and no tail deadline", out, rebaseNewHeadSHA)
	}
	if m := sd.stub.merges(); len(m) != 0 {
		t.Errorf("merge POSTs = %d, want 0", len(m))
	}
	if got := attributedSHAs(sd.au); len(got) != 0 {
		t.Errorf("attributed shas = %v, want none on the already-contains-base arm", got)
	}
	a := branchRebasedAudit(sd.au)
	if a == nil || a.ActorKind == nil || *a.ActorKind != audit.ActorSystem {
		t.Error("want one branch_rebased row under the system actor")
	}
}

// TestAdvanceRunBranch_MergeRefusalsWriteNothing: a conflicting or failed
// merge is a TYPED refusal carrying the anchors a caller needs (the PR, the
// branch, the base and the head the merge was attempted against, plus the
// merge error), and NOTHING is appended — the core never starts a
// conflict-resolution pass itself (that 202 arm is the HTTP caller's).
func TestAdvanceRunBranch_MergeRefusalsWriteNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stub     func() *rebaseGitHub
		wantKind string
		conflict bool
	}{
		{"conflict", conflictRebaseStub, rebaseAdvanceRefusalConflict, true},
		{"merge failed", func() *rebaseGitHub {
			stub := cleanRebaseStub()
			stub.mergeStatus = http.StatusInternalServerError
			stub.mergeBody = `{"message":"boom"}`
			return stub
		}, rebaseAdvanceRefusalMergeFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := seedRebaseRun(t, tc.stub(), rebaseOpts{})
			out, refusal := sd.s.advanceRunBranch(context.Background(), sd.rr.getRuns[sd.runID],
				mergeCandidateSystemActor(), "")
			if out != nil || refusal == nil {
				t.Fatalf("out=%+v refusal=%+v, want a refusal and no outcome", out, refusal)
			}
			if refusal.Kind != tc.wantKind || refusal.PRNumber != 77 || refusal.Branch != rebaseBranchName ||
				refusal.BaseRef != rebaseBaseRef || refusal.HeadSHA != rebasePriorHeadSHA || refusal.Err == nil {
				t.Errorf("refusal = %+v, want kind %s anchored on PR 77 %s<-%s at %s with the merge error",
					refusal, tc.wantKind, rebaseBranchName, rebaseBaseRef, rebasePriorHeadSHA)
			}
			if got := errors.Is(refusal.Err, forge.ErrMergeConflict); got != tc.conflict {
				t.Errorf("errors.Is(err, ErrMergeConflict) = %v, want %v", got, tc.conflict)
			}
			assertMergeAttemptedNothingWritten(t, sd)
			sd.au.mu.Lock()
			appended := len(sd.au.appended)
			sd.au.mu.Unlock()
			if appended != 0 {
				t.Errorf("audit rows appended = %d, want 0 — a merge refusal writes nothing", appended)
			}
		})
	}
}

// TestAdvanceRunBranch_RefusesBeforeAnyForgeCall covers the core's own
// guards, which the HTTP shell never reaches (it answers 503 / always derives
// a subject first) but a non-request caller can: an unwired server, a nil run
// and an actor with no subject each refuse not_determinable with ZERO forge
// calls and nothing appended.
func TestAdvanceRunBranch_RefusesBeforeAnyForgeCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(sd *rebaseSeed) (*run.Run, mergeCandidateActor)
	}{
		{"nil run", func(sd *rebaseSeed) (*run.Run, mergeCandidateActor) {
			return nil, mergeCandidateSystemActor()
		}},
		{"no GitHub client", func(sd *rebaseSeed) (*run.Run, mergeCandidateActor) {
			sd.s.cfg.GitHub = nil
			return sd.rr.getRuns[sd.runID], mergeCandidateSystemActor()
		}},
		{"no actor subject", func(sd *rebaseSeed) (*run.Run, mergeCandidateActor) {
			return sd.rr.getRuns[sd.runID], mergeCandidateActor{Kind: audit.ActorSystem}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := seedRebaseRun(t, cleanRebaseStub(), rebaseOpts{})
			runRow, actor := tc.setup(sd)
			out, refusal := sd.s.advanceRunBranch(context.Background(), runRow, actor, "")
			if out != nil || refusal == nil || refusal.Kind != rebaseAdvanceRefusalNotDeterminable || refusal.Reason == "" {
				t.Fatalf("out=%+v refusal=%+v, want a not_determinable refusal with a reason", out, refusal)
			}
			if n := prCalls(sd.stub); n != 0 {
				t.Errorf("GET /pulls calls = %d, want 0 — the guard must refuse before any forge read", n)
			}
			assertNoWriteBeforeMerge(t, sd)
			sd.au.mu.Lock()
			appended := len(sd.au.appended)
			sd.au.mu.Unlock()
			if appended != 0 {
				t.Errorf("audit rows appended = %d, want 0", appended)
			}
		})
	}
}

// --- E87.2 / #4293: ADR-096 verdict transfer on the rebase verb ---

// seedTransferRebase is seedMCVRebase whose PRIOR head rebasePriorHeadSHA is a
// base-advance head with a RECORDED passed verdict, the run bound to a working
// dir, the inputs seam faked and the classifier answering cls.
func seedTransferRebase(t *testing.T, stub *rebaseGitHub, mode MergeCandidateTransferMode, cls *fakeTransferClassifier) (*rebaseSeed, *run.Stage) {
	t.Helper()
	sd := seedMCVRebase(t, stub)
	sd.rr.getRuns[sd.runID].WorkingDir = mctWorkDir
	sd.s.cfg.MergeCandidateTransfer = MergeCandidateTransferConfig{Mode: mode, Classifier: cls}
	sd.s.transferInputs = func(context.Context, string, string, string, string) (*mergeCandidateTransferInputs, error) {
		return &mergeCandidateTransferInputs{
			Delta: basedelta.DeltaInputs{FromBase: mctFromBase, ToBase: mctToBase,
				DeltaPaths: []string{"b/b.go"}, PRPaths: []string{"a/a.go"}},
			Workspaces: []string{"/ws/base", "/ws/candidate"},
		}, nil
	}
	impl := crImplementStage(t, sd)
	seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{
		"new_head_sha": rebasePriorHeadSHA, "merge_commit_sha": rebasePriorHeadSHA, "already_up_to_date": false})
	seedMCVRow(sd, &impl.ID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: rebasePriorHeadSHA, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
		Result: mergeCandidateResultPassed, OutputUntrusted: true})
	return sd, impl
}

func independentClassifier() *fakeTransferClassifier {
	return &fakeTransferClassifier{res: basedelta.Result{Independent: true, Reason: basedelta.ReasonIndependent}}
}

// TestRebaseRunBranch_ShadowModeNeverSkipsPass: the prior head is passed and
// the classifier answers independent, so a skip is reachable — only the mode
// check keeps the pass. The pass runs for the new head and the would-be
// decision lands as an INTERNAL shadow row, never a transferred one.
func TestRebaseRunBranch_ShadowModeNeverSkipsPass(t *testing.T) {
	cls := independentClassifier()
	sd, impl := seedTransferRebase(t, cleanRebaseStub(), MergeCandidateTransferShadow, cls)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	sd.s.waitMergeCandidateTransferShadows()

	tr := mcvTriggerPayloads(t, sd.au)
	if len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseNewHeadSHA {
		t.Fatalf("triggers = %+v, want one pass for %s", tr, rebaseNewHeadSHA)
	}
	if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyState != mergeCandidateStateInFlight {
		t.Errorf("response = triggered %v state %q, want true/in_flight", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyState)
	}
	if impl.State != run.StageStatePending {
		t.Errorf("implement = %q, want pending (re-opened)", impl.State)
	}
	if n := len(auditEntries(sd.au, CategoryMergeCandidateVerdictTransferred)); n != 0 {
		t.Errorf("transferred rows = %d in shadow, want 0", n)
	}
	sh := transferRows(sd.au, CategoryMergeCandidateVerdictTransferShadow)
	if len(sh) != 1 || sh[0].WouldTransfer == nil || !*sh[0].WouldTransfer || sh[0].FromHead != rebasePriorHeadSHA ||
		sh[0].ToHead != rebaseNewHeadSHA || sh[0].Mode != string(MergeCandidateTransferShadow) {
		t.Errorf("shadow rows = %+v, want one would_transfer %s → %s mode shadow", sh, rebasePriorHeadSHA, rebaseNewHeadSHA)
	}
	if cls.count() != 1 {
		t.Errorf("classifier calls = %d, want 1 (async shadow)", cls.count())
	}
}

// TestRebaseRunBranch_EnforceTransferSkipsPass: an independent delta writes
// the transferred row and starts NO pass; the 200 answers passed with a note
// naming only the two SHAs. The classification sub-budget is the 30s default,
// inside the verb's rebasePostMergeTailBudget.
func TestRebaseRunBranch_EnforceTransferSkipsPass(t *testing.T) {
	cls := independentClassifier()
	sd, impl := seedTransferRebase(t, cleanRebaseStub(), MergeCandidateTransferEnforce, cls)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))

	if n := len(mcvTriggerPayloads(t, sd.au)); n != 0 {
		t.Fatalf("trigger rows = %d, want 0 (the verdict transferred)", n)
	}
	if impl.State != run.StageStateSucceeded {
		t.Errorf("implement = %q, want succeeded (not re-opened)", impl.State)
	}
	rows := transferRows(sd.au, CategoryMergeCandidateVerdictTransferred)
	if len(rows) != 1 || rows[0].FromHead != rebasePriorHeadSHA || rows[0].ToHead != rebaseNewHeadSHA ||
		rows[0].ReasonCode != transferReasonIndependent || rows[0].Mode != string(MergeCandidateTransferEnforce) {
		t.Fatalf("transferred rows = %+v, want one independent %s → %s", rows, rebasePriorHeadSHA, rebaseNewHeadSHA)
	}
	if resp.MergeCandidateVerifyState != mergeCandidateStatePassed || resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyRefusal != "" {
		t.Errorf("response = state %q triggered %v refusal %q, want passed/false/none",
			resp.MergeCandidateVerifyState, resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyRefusal)
	}
	for _, want := range []string{rebasePriorHeadSHA, rebaseNewHeadSHA, "TRANSFERRED"} {
		if !strings.Contains(resp.MergeCandidateVerifyNote, want) {
			t.Errorf("note must name %q: %q", want, resp.MergeCandidateVerifyNote)
		}
	}
	if cls.deadline <= 0 || cls.deadline > mergeCandidateTransferDefaultDeadline {
		t.Errorf("classifier sub-budget = %s, want (0, %s]", cls.deadline, mergeCandidateTransferDefaultDeadline)
	}
	st, err := sd.s.mergeCandidateVerifyState(context.Background(), sd.rr.getRuns[sd.runID], rebaseNewHeadSHA)
	if err != nil || st.State != mergeCandidateStatePassed || st.Source != mergeCandidateSourceTransferred {
		t.Errorf("new head state = %+v, %v; want passed/transferred", st, err)
	}
}

// TestRebaseRunBranch_EnforceTailBudgetWins: a configured transfer Deadline
// past the verb's tail budget is capped by rebasePostMergeTailBudget minus
// the row-write reserve — the verb's tail budget wins, never the configured
// or basedelta's 5-minute ceiling.
func TestRebaseRunBranch_EnforceTailBudgetWins(t *testing.T) {
	cls := independentClassifier()
	sd, _ := seedTransferRebase(t, cleanRebaseStub(), MergeCandidateTransferEnforce, cls)
	sd.s.cfg.MergeCandidateTransfer.Deadline = 10 * time.Minute

	decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))
	if limit := rebasePostMergeTailBudget - rebaseTransferWriteReserve; cls.deadline <= 0 || cls.deadline > limit {
		t.Errorf("classifier sub-budget = %s, want (0, %s]", cls.deadline, limit)
	}
}

// TestRebaseRunBranch_EnforceRefusedTriggersPassAndRecordsReason: a
// dependent delta records the refusal and runs the pass; the classifier's
// UNTRUSTED detail never reaches the response.
func TestRebaseRunBranch_EnforceRefusedTriggersPassAndRecordsReason(t *testing.T) {
	cls := &fakeTransferClassifier{res: basedelta.Result{Reason: basedelta.PrefixReachOverlap + mctHostile}}
	sd, impl := seedTransferRebase(t, cleanRebaseStub(), MergeCandidateTransferEnforce, cls)

	w := postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	resp := decodeRebase(t, w)

	rows := transferRows(sd.au, CategoryMergeCandidateVerdictTransferRefused)
	if len(rows) != 1 || rows[0].ReasonCode != transferReasonReachOverlap || !rows[0].ReasonUntrusted ||
		rows[0].ToHead != rebaseNewHeadSHA || rows[0].Mode != string(MergeCandidateTransferEnforce) {
		t.Fatalf("refused rows = %+v, want one reach_overlap for %s", rows, rebaseNewHeadSHA)
	}
	if n := len(auditEntries(sd.au, CategoryMergeCandidateVerdictTransferred)); n != 0 {
		t.Errorf("transferred rows = %d, want 0", n)
	}
	tr := mcvTriggerPayloads(t, sd.au)
	if len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseNewHeadSHA || tr[0].Cause != mergeCandidateCauseBaseAdvance {
		t.Fatalf("triggers = %+v, want one base_advance pass for %s", tr, rebaseNewHeadSHA)
	}
	if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyState != mergeCandidateStateInFlight || impl.State != run.StageStatePending {
		t.Errorf("response triggered %v state %q, implement %q; want true/in_flight/pending",
			resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyState, impl.State)
	}
	if body := w.Body.String(); strings.Contains(body, "onerror") || strings.Contains(body, "evil.example") {
		t.Errorf("the response carries classifier text: %s", body)
	}
}

// TestRebaseRunBranch_ConflictResolutionHeadNeverTransfers: the prior head is
// passed, then a conflict-resolution push lands; the already-up-to-date arm
// re-triggers that head with cause conflict_resolution and, in either mode,
// classifies nothing and writes no transfer, refused or shadow row.
func TestRebaseRunBranch_ConflictResolutionHeadNeverTransfers(t *testing.T) {
	for _, mode := range []MergeCandidateTransferMode{MergeCandidateTransferEnforce, MergeCandidateTransferShadow} {
		t.Run(string(mode), func(t *testing.T) {
			cls := independentClassifier()
			sd, impl := seedTransferRebase(t, upToDateRebaseStub(), mode, cls)
			seedMCVRow(sd, &impl.ID, CategoryConflictResolutionPushed, map[string]any{"head_sha": rebaseNewHeadSHA})

			resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))
			sd.s.waitMergeCandidateTransferShadows()

			tr := mcvTriggerPayloads(t, sd.au)
			if len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseNewHeadSHA || tr[0].Cause != mergeCandidateCauseConflictResolution {
				t.Fatalf("triggers = %+v, want one conflict_resolution pass for %s", tr, rebaseNewHeadSHA)
			}
			if !resp.MergeCandidateVerifyTriggered {
				t.Error("the conflict-resolution head was not re-triggered")
			}
			assertNoTransferActivity(t, sd, cls)
		})
	}
}

// TestRebaseRunBranch_AlreadyUpToDateNeverClassifies: an up-to-date call on
// an unverified base-advance head re-triggers it and never classifies, even
// with a passed prior head and an independent classifier.
func TestRebaseRunBranch_AlreadyUpToDateNeverClassifies(t *testing.T) {
	for _, mode := range []MergeCandidateTransferMode{MergeCandidateTransferEnforce, MergeCandidateTransferShadow} {
		t.Run(string(mode), func(t *testing.T) {
			cls := independentClassifier()
			sd, _ := seedTransferRebase(t, upToDateRebaseStub(), mode, cls)
			seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{
				"new_head_sha": rebaseNewHeadSHA, "merge_commit_sha": rebaseNewHeadSHA, "already_up_to_date": false})

			resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))
			sd.s.waitMergeCandidateTransferShadows()

			if !resp.AlreadyUpToDate || !resp.MergeCandidateVerifyTriggered {
				t.Fatalf("response up-to-date %v triggered %v, want true/true", resp.AlreadyUpToDate, resp.MergeCandidateVerifyTriggered)
			}
			assertNoTransferActivity(t, sd, cls)
		})
	}
}

func assertNoTransferActivity(t *testing.T, sd *rebaseSeed, cls *fakeTransferClassifier) {
	t.Helper()
	if cls.count() != 0 {
		t.Errorf("classifier calls = %d, want 0", cls.count())
	}
	for _, c := range []string{CategoryMergeCandidateVerdictTransferred, CategoryMergeCandidateVerdictTransferRefused,
		CategoryMergeCandidateVerdictTransferShadow} {
		if n := len(auditEntries(sd.au, c)); n != 0 {
			t.Errorf("%s rows = %d, want 0", c, n)
		}
	}
}

// R3 (fix-up): the post-merge re-read observes a CONCURRENT PUSH (the new head
// is not the merge commit this call created), so the advance is not clean:
// enforce records not_clean_advance, never classifies or transfers, and runs
// the pass for the observed head. Counterfactual: drop the newHead ==
// merge-commit check and the independent classifier transfers — RED.
func TestRebaseRunBranch_EnforceConcurrentPushNeverTransfers(t *testing.T) {
	cls := independentClassifier()
	stub := cleanRebaseStub()
	stub.headSHASeq = []string{rebasePriorHeadSHA, rebasePriorHeadSHA, rebaseRacerSHA}
	sd, _ := seedTransferRebase(t, stub, MergeCandidateTransferEnforce, cls)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))

	if resp.MergeCommitSHA != rebaseNewHeadSHA || resp.NewHeadSHA != rebaseRacerSHA {
		t.Fatalf("fixture: merge %q new head %q, want merge %s superseded by the racer %s",
			resp.MergeCommitSHA, resp.NewHeadSHA, rebaseNewHeadSHA, rebaseRacerSHA)
	}
	if n := len(auditEntries(sd.au, CategoryMergeCandidateVerdictTransferred)); n != 0 {
		t.Fatalf("transferred rows = %d, want 0 for a concurrent-push head", n)
	}
	rows := transferRows(sd.au, CategoryMergeCandidateVerdictTransferRefused)
	if len(rows) != 1 || rows[0].ReasonCode != transferReasonNotCleanAdvance || rows[0].ToHead != rebaseRacerSHA {
		t.Errorf("refused rows = %+v, want one not_clean_advance for %s", rows, rebaseRacerSHA)
	}
	if tr := mcvTriggerPayloads(t, sd.au); len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseRacerSHA {
		t.Errorf("triggers = %+v, want one pass for the observed head %s", tr, rebaseRacerSHA)
	}
	if cls.count() != 0 {
		t.Errorf("classifier calls = %d, want 0", cls.count())
	}
}

// S2a (fix-up): in SHADOW a classifier that blocks never delays the 200 — the
// pass starts, the response returns, and the shadow row lands only after the
// classifier is released. Counterfactual: run the shadow decision on the
// handler goroutine and the 200 waits on the classifier — RED.
func TestRebaseRunBranch_ShadowBlockingClassifierNeverDelaysThe200(t *testing.T) {
	cls := gatedClassifier(t)
	sd, _ := seedTransferRebase(t, cleanRebaseStub(), MergeCandidateTransferShadow, cls)
	sd.s.cfg.MergeCandidateTransfer.Deadline = 10 * time.Minute

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
	}()
	var w *httptest.ResponseRecorder
	select {
	case w = <-done:
	case <-time.After(timescale.D(20 * time.Second)):
		t.Fatal("the rebase 200 waited on the blocked shadow classification")
	}
	resp := decodeRebase(t, w)
	awaitEntered(t, cls)
	if tr := mcvTriggerPayloads(t, sd.au); len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseNewHeadSHA || !resp.MergeCandidateVerifyTriggered {
		t.Fatalf("triggers = %+v (triggered %v), want the pass started for %s before the shadow decision", tr, resp.MergeCandidateVerifyTriggered, rebaseNewHeadSHA)
	}
	if n := len(auditEntries(sd.au, CategoryMergeCandidateVerdictTransferShadow)); n != 0 {
		t.Fatalf("shadow rows = %d while the classifier is blocked, want 0", n)
	}
	close(cls.gate)
	sd.s.waitMergeCandidateTransferShadows()
	if sh := transferRows(sd.au, CategoryMergeCandidateVerdictTransferShadow); len(sh) != 1 || !*sh[0].WouldTransfer {
		t.Errorf("shadow rows after release = %+v, want one would_transfer", sh)
	}
}

// TestRebase_IneligibleRunAnswersNotQueued (ADR-093 slice 1, E87.4 / #4295):
// the rebase verb renders the serializer's not_queued answer — state, a note
// naming the reasons and fishhawk_merge_run — and re-opens nothing.
func TestRebase_IneligibleRunAnswersNotQueued(t *testing.T) {
	f := newMCQFixture(t)
	r := f.seed("nq", "n0", []byte(mqeSpecYAML))
	f.behind(r, "n0", "n1")
	f.raiseConcern(r, "high", "")
	resp := f.rebase(r)
	if resp.MergeCandidateVerifyState != mergeCandidateStateNotQueued || resp.MergeCandidateVerifyTriggered ||
		resp.MergeCandidateVerifyRefusal != "" {
		t.Fatalf("rebase = state %q triggered=%v refusal %q, want not_queued", resp.MergeCandidateVerifyState,
			resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyRefusal)
	}
	if resp.FixupWarning != "" || len(resp.FixupRefs) != 0 {
		t.Fatalf("clean sample unexpectedly carried a fix-up: %+v", resp)
	}
	requireRESTFixupAdvice(t, resp.MergeCandidateVerifyNote, "approve the pull request")
	for _, want := range []string{mergeQueueReasonNotApproved, mergeQueueReasonBlockingConcernOpen, "fishhawk_merge_run"} {
		if !strings.Contains(resp.MergeCandidateVerifyNote, want) {
			t.Fatalf("note %q does not name %s", resp.MergeCandidateVerifyNote, want)
		}
	}
	if st := f.stageState(r.impl.ID); st != run.StageStateSucceeded {
		t.Fatalf("implement = %s, want succeeded (no re-open)", st)
	}
	if es := f.entries(r); len(es) != 0 {
		t.Fatalf("queue entries = %d, want 0", len(es))
	}
}

// --- ADR-112 R1(a)(ii) advance integrity ---------------------------------

// TestAdvanceRunBranch_CleanVerifiedModes pins one row per advance-integrity
// mode. Each asserts the branch_rebased payload read back from the audit
// chain AND that the advance itself succeeded: the parent check never refuses
// an advance, it only decides clean_verified.
func TestAdvanceRunBranch_CleanVerifiedModes(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(*rebaseGitHub)
		upToDate    bool
		wantVerify  bool
		wantBaseTip string
	}{
		{"parents are (prior, base tip)", func(*rebaseGitHub) {}, false, true, rebaseBaseTipSHA},
		{"wrong second parent", func(g *rebaseGitHub) { g.wrongParent = "9999999999999999999999999999999999999999" }, false, false, rebaseBaseTipSHA},
		{"commit read 500", func(g *rebaseGitHub) { g.commitStatus = http.StatusInternalServerError }, false, false, rebaseBaseTipSHA},
		{"base-tip read 500", func(g *rebaseGitHub) { g.baseTipStatus = http.StatusInternalServerError }, false, false, ""},
		{"base-tip 404 (absent)", func(g *rebaseGitHub) { g.baseTipStatus = http.StatusNotFound }, false, false, ""},
		{"already up to date", func(*rebaseGitHub) {}, true, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := cleanRebaseStub()
			if tc.upToDate {
				stub = upToDateRebaseStub()
			}
			tc.mutate(stub)
			sd := seedRebaseRun(t, stub, rebaseOpts{})
			out, refusal := sd.s.advanceRunBranch(context.Background(), sd.rr.getRuns[sd.runID],
				mergeCandidateSystemActor(), "advance-integrity")
			if refusal != nil {
				t.Fatalf("advance refused (%s: %s); the parent check must never refuse an advance", refusal.Kind, refusal.Reason)
			}
			if out.MergePerformed == tc.upToDate {
				t.Fatalf("MergePerformed = %v, want %v", out.MergePerformed, !tc.upToDate)
			}
			if out.CleanVerified != tc.wantVerify || out.BaseTipSHA != tc.wantBaseTip {
				t.Errorf("outcome clean_verified=%v base_tip=%q, want %v %q", out.CleanVerified, out.BaseTipSHA, tc.wantVerify, tc.wantBaseTip)
			}
			p := decodeBranchRebased(t, sd.au)
			if p.CleanVerified == nil {
				t.Fatal("branch_rebased row carries no clean_verified key; it must ALWAYS be written")
			}
			if *p.CleanVerified != tc.wantVerify || p.BaseTipSHA != tc.wantBaseTip {
				t.Errorf("branch_rebased clean_verified=%v base_tip_sha=%q, want %v %q", *p.CleanVerified, p.BaseTipSHA, tc.wantVerify, tc.wantBaseTip)
			}
		})
	}
}

// TestAdvanceRunBranch_EmptyMergeSHAIsNotVerified: a merge whose sha did not
// decode reads no commit and records clean_verified false.
func TestAdvanceRunBranch_EmptyMergeSHAIsNotVerified(t *testing.T) {
	stub := cleanRebaseStub()
	stub.mergeBody = `{}`
	sd := seedRebaseRun(t, stub, rebaseOpts{})
	out, refusal := sd.s.advanceRunBranch(context.Background(), sd.rr.getRuns[sd.runID], mergeCandidateSystemActor(), "")
	if refusal != nil {
		t.Fatalf("refused: %+v", refusal)
	}
	if out.CleanVerified {
		t.Error("CleanVerified = true with an empty merge sha")
	}
	stub.mu.Lock()
	reads := stub.commitReads
	stub.mu.Unlock()
	if reads != 0 {
		t.Errorf("commit reads = %d, want 0 (no merge sha to read)", reads)
	}
}

// TestMergeParentsAre pins the exact-list comparison.
func TestMergeParentsAre(t *testing.T) {
	for _, tc := range []struct {
		parents []string
		want    bool
	}{
		{[]string{"p", "b"}, true},
		{[]string{"b", "p"}, false},
		{[]string{"p"}, false},
		{[]string{"p", "b", "x"}, false},
		{nil, false},
	} {
		if got := mergeParentsAre(tc.parents, "p", "b"); got != tc.want {
			t.Errorf("mergeParentsAre(%v) = %v, want %v", tc.parents, got, tc.want)
		}
	}
}

// TestRebaseRunBranch_EnforceWrongParentDoesNotTransfer is the ADR-096 row on
// the rebase verb: everything a transfer needs is in place (passed prior head,
// an independent classifier, enforce mode), but the merge commit's second
// parent is not the base tip, so the advance is NOT clean — no
// merge_candidate_verdict_transferred row is written and a pass is triggered.
func TestRebaseRunBranch_EnforceWrongParentDoesNotTransfer(t *testing.T) {
	cls := independentClassifier()
	stub := cleanRebaseStub()
	stub.wrongParent = "9999999999999999999999999999999999999999"
	sd, _ := seedTransferRebase(t, stub, MergeCandidateTransferEnforce, cls)

	resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))

	if n := len(auditEntries(sd.au, CategoryMergeCandidateVerdictTransferred)); n != 0 {
		t.Fatalf("transferred rows = %d, want 0 (parents unverified)", n)
	}
	tr := mcvTriggerPayloads(t, sd.au)
	if len(tr) != 1 || tr[0].ExpectedHeadSHA != rebaseNewHeadSHA {
		t.Fatalf("triggers = %+v, want one pass for %s", tr, rebaseNewHeadSHA)
	}
	if resp.MergeCandidateVerifyState == mergeCandidateStatePassed {
		t.Errorf("response state = passed; an unverified advance must not transfer")
	}
	if cls.count() != 0 {
		t.Errorf("classifier calls = %d, want 0 (decided not_clean_advance before classifying)", cls.count())
	}
}

// TestReanchorOnTransfer_KeepsMergingPhase (ADR-093 D8, ruling R8g): a
// transfer re-anchor moves the anchor of a live entry in phase merging or
// settling but KEEPS its phase, so it cannot overwrite the record of a
// dispatched queue claim; a pre-merge step (verifying) still becomes passed.
func TestReanchorOnTransfer_KeepsMergingPhase(t *testing.T) {
	for _, tc := range []struct {
		phase, want mergequeue.Phase
	}{
		{mergequeue.PhaseMerging, mergequeue.PhaseMerging},
		{mergequeue.PhaseSettling, mergequeue.PhaseSettling},
		{mergequeue.PhaseVerifying, mergequeue.PhasePassed},
		{mergequeue.PhaseAdvancing, mergequeue.PhasePassed},
		{mergequeue.PhasePassed, mergequeue.PhasePassed},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			w := newMQMWorld(t)
			r, _ := mqrvSeed(w, "a", "a1", tc.phase, true)
			w.srv.reanchorMergeCandidateQueueOnTransfer(context.Background(), r.id, "a2")
			e := w.active(r)
			if e.AnchoredHeadSHA != "a2" {
				t.Fatalf("anchor = %s, want a2 (the re-anchor still moves it)", e.AnchoredHeadSHA)
			}
			if e.State != mergequeue.StateLive || e.Phase != tc.want {
				t.Fatalf("entry = %s/%s, want live/%s", e.State, e.Phase, tc.want)
			}
		})
	}
}

// TestRebaseRunBranch_UpToDateStartsHeldDecomposedParentFanInPass pins the
// #4846 R7 remedy on the REAL startMergeCandidateVerifyPass: a decomposed
// parent held at acceptance whose fan-in verify pass never started (implement
// succeeded, acceptance and review pending, no trigger row) is recovered by
// fishhawk_rebase_run_branch on the up-to-date consolidated branch. The
// already-up-to-date arm classifies the head fan_in (rule 5: a slices_integrated
// row) and starts the verify-only pass directly, re-opening implement while
// acceptance stays pending (TolerateUndispatchedAcceptance). The negative
// subtest drops the slices_integrated row: the head reads not_required and no
// pass starts, so rule 5 is the only source of the fan_in cause here.
func TestRebaseRunBranch_UpToDateStartsHeldDecomposedParentFanInPass(t *testing.T) {
	seed := func(t *testing.T, integrated bool) (*rebaseSeed, *run.Stage, *run.Stage) {
		t.Helper()
		sd := seedMCVRebase(t, upToDateRebaseStub())
		impl := crImplementStage(t, sd)
		child := &run.Run{ID: uuid.New(), Repo: "x/y", State: run.StateSucceeded, DecomposedFrom: &sd.runID}
		sd.rr.getRuns[child.ID] = child
		acc := &run.Stage{ID: uuid.New(), RunID: sd.runID, Type: run.StageTypeAcceptance,
			ExecutorKind: run.ExecutorAgent, State: run.StageStatePending, Sequence: 1}
		sd.rr.getStages[acc.ID] = acc
		sd.review.State = run.StageStatePending
		sd.rr.stagesByRunID[sd.runID] = []*run.Stage{impl, acc, sd.review}
		if integrated {
			seedMCVRow(sd, nil, "slices_integrated", map[string]any{
				"consolidated_branch": rebaseBranchName, "child_run_ids": []string{child.ID.String()},
			})
		}
		return sd, impl, acc
	}

	t.Run("slices_integrated_starts_fan_in_pass", func(t *testing.T) {
		sd, impl, acc := seed(t, true)
		resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
			rebaseBranchRequest{Confirm: true}, withRebaseOperator))
		if !resp.MergeCandidateVerifyTriggered || resp.MergeCandidateVerifyState != mergeCandidateStateInFlight {
			t.Errorf("response triggered/state = %v/%q, want true/in_flight", resp.MergeCandidateVerifyTriggered, resp.MergeCandidateVerifyState)
		}
		triggers := mcvTriggerPayloads(t, sd.au)
		if len(triggers) != 1 {
			t.Fatalf("stage_merge_candidate_verify_triggered rows = %d, want exactly 1", len(triggers))
		}
		if triggers[0].Cause != mergeCandidateCauseFanIn || triggers[0].ExpectedHeadSHA != rebaseNewHeadSHA {
			t.Errorf("trigger = %+v, want cause fan_in for the live head %s", triggers[0], rebaseNewHeadSHA)
		}
		if impl.State != run.StageStatePending {
			t.Errorf("implement state = %q, want pending (re-opened for the verify-only pass)", impl.State)
		}
		if acc.State != run.StageStatePending || sd.review.State != run.StageStatePending {
			t.Errorf("acceptance/review = %q/%q, want pending/pending", acc.State, sd.review.State)
		}
	})

	t.Run("no_slices_integrated_starts_nothing", func(t *testing.T) {
		sd, impl, _ := seed(t, false)
		resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID,
			rebaseBranchRequest{Confirm: true}, withRebaseOperator))
		if resp.MergeCandidateVerifyTriggered {
			t.Error("merge_candidate_verify_triggered = true, want false without rule 5's slices_integrated row")
		}
		if n := len(mcvTriggerPayloads(t, sd.au)); n != 0 {
			t.Errorf("trigger rows = %d, want 0", n)
		}
		if impl.State != run.StageStateSucceeded {
			t.Errorf("implement state = %q, want succeeded (not re-opened)", impl.State)
		}
	})
}

// Check the wire keys independently of rebaseBranchResponse. Both writers
// must report the observation that preceded the first forge read.
func requireRebaseFixup(t *testing.T, rec *httptest.ResponseRecorder, want fixupRef) {
	t.Helper()
	var wire struct {
		Warning string     `json:"fixup_warning"`
		Refs    []fixupRef `json:"fixup_refs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"WARNING", "Pre-action", want.Phase, want.StageID.String(),
		fmt.Sprintf("trigger %d", want.TriggerSequence), want.ActorSubject, "move the head", "gate-view"} {
		if !strings.Contains(wire.Warning, part) {
			t.Fatalf("pre-rebase warning lacks %q: %q", part, wire.Warning)
		}
	}
	if len(wire.Refs) != 1 || wire.Refs[0] != want {
		t.Fatalf("pre-rebase refs = %+v, want [%+v]", wire.Refs, want)
	}
}

func TestRebaseFixupWarnings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state run.StageState
		phase string
	}{
		{"merged_settles_during_advance", run.StageStateRunning, "running"},
		{"up_to_date", run.StageStateAwaitingHostDispatch, "queued"},
		{"id_less", run.StageStatePending, "queued"},
		{"settled", run.StageStateRunning, ""},
		{"unrelated_run", run.StageStateRunning, ""},
		{"read_failure", run.StageStateRunning, ""},
		{"conflict_handoff", run.StageStateRunning, "running"},
		{"same_stage_conflict", run.StageStateRunning, ""},
		{"merge_error", run.StageStateRunning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := cleanRebaseStub()
			switch tc.name {
			case "up_to_date":
				stub = upToDateRebaseStub()
			case "conflict_handoff", "same_stage_conflict":
				stub = conflictRebaseStub()
			case "merge_error":
				stub.mergeStatus, stub.mergeBody = http.StatusInternalServerError, `{"message":"private-forge-error"}`
			}
			sd := seedRebaseRun(t, stub, rebaseOpts{})
			rb := &fixupAuditReadback{auditFake: sd.au}
			sd.s.cfg.AuditRepo = rb
			impl := crImplementStage(t, sd)
			active := impl
			if tc.name == "conflict_handoff" {
				active = &run.Stage{ID: uuid.New(), RunID: sd.runID, Type: run.StageTypeImplement, Sequence: impl.Sequence - 1} // before it: a stage after it would hold the re-open
				sd.rr.getStages[active.ID] = active
				sd.rr.stagesByRunID[sd.runID] = append(sd.rr.stagesByRunID[sd.runID], active)
			}
			active.State = tc.state
			ids := []uuid.UUID{uuid.New()}
			if tc.name == "id_less" {
				ids = []uuid.UUID{}
			}
			trigger := advisoryTrigger(active, 42, ids)
			sd.au.seeded = []*audit.Entry{trigger}
			settle := func() { seedMCVRow(sd, &active.ID, CategoryFixupNoChanges, struct{}{}) }
			switch tc.name {
			case "merged_settles_during_advance":
				stub.onPRCall = func(n int) {
					if n == 1 {
						settle()
					}
				}
			case "settled":
				settle()
			case "unrelated_run":
				other := uuid.New()
				trigger.RunID = &other
			case "read_failure":
				sd.au.listByCategoryErrCategory = CategoryStageFixupTriggered
			}
			req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+sd.runID.String()+"/rebase-branch", strings.NewReader(`{"confirm":true}`))
			req.Header.Set("Authorization", "Bearer "+sd.bearer)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			sd.s.Handler().ServeHTTP(rec, req)
			body := rec.Body.String()
			for _, private := range []string{"private-note", "wrong-actor", "private-forge-error", "auditFake:"} {
				if strings.Contains(body, private) {
					t.Fatalf("leaked %q: %s", private, body)
				}
			}
			if tc.phase != "" {
				requireRebaseFixup(t, rec, fixupRef{StageID: active.ID, TriggerSequence: 42, Phase: tc.phase,
					ActorKind: audit.ActorUser, ActorSubject: "github:submitter"})
			} else if tc.name == "read_failure" {
				if !strings.Contains(body, "Fix-up evidence incomplete") || strings.Contains(body, "fixup_refs") {
					t.Fatalf("want caution without attributed refs: %s", body)
				}
			} else if strings.Contains(body, "fixup_warning") || strings.Contains(body, "fixup_refs") {
				t.Fatalf("unexpected advisory: %s", body)
			}
			switch tc.name {
			case "same_stage_conflict", "merge_error":
				code, status := "rebase_conflict", http.StatusUnprocessableEntity
				if tc.name == "merge_error" {
					code, status = "rebase_merge_failed", http.StatusBadGateway
				}
				msg, _ := nmrErr(t, rec.Body.Bytes(), code)
				ref := rec.Header().Get("X-Request-ID")
				if rec.Code != status || (status == http.StatusUnprocessableEntity && !strings.Contains(msg, "running")) ||
					(status == http.StatusBadGateway && (ref == "" || !strings.Contains(body, `"error_ref":"`+ref+`"`))) ||
					len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)) != 0 {
					t.Fatalf("unexpected refusal %d: %s", rec.Code, body)
				}
				assertMergeAttemptedNothingWritten(t, sd)
				return
			case "conflict_handoff":
				var result rebaseBranchResponse
				if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
					!result.ConflictResolutionTriggered || result.ConflictResolutionStageID != impl.ID.String() ||
					result.ConflictResolutionPass != 1 || result.NewHeadSHA != "" || result.PriorHeadSHA != rebasePriorHeadSHA ||
					impl.State != run.StageStatePending || active.State != run.StageStateRunning ||
					len(auditEntries(sd.au, CategoryStageConflictResolutionTriggered)) != 1 {
					t.Fatalf("unexpected handoff %d: %s", rec.Code, body)
				}
				assertConflictWroteNothingToTheBranch(t, sd)
				return
			}
			result := decodeRebase(t, rec)
			p := decodeBranchRebased(t, sd.au)
			if result.NewHeadSHA != rebaseNewHeadSHA || p.NewHeadSHA != result.NewHeadSHA ||
				result.MechanismNote != rebaseMechanismNote || !result.AuditCheckRepublished ||
				result.AlreadyUpToDate != (tc.name == "up_to_date") {
				t.Fatalf("unexpected advance %+v, audit %+v", result, p)
			}
			if pubs := checkPublications(sd.creator); len(pubs) != 1 || pubs[0] != result.NewHeadSHA {
				t.Fatalf("publications = %v", pubs)
			}
			attrs := attributedSHAs(sd.au)
			if result.AlreadyUpToDate {
				if len(stub.merges()) != 0 || len(attrs) != 0 {
					t.Fatal("up-to-date rebase merged or attributed a commit")
				}
			} else if len(stub.merges()) != 1 || len(attrs) != 1 || attrs[0] != rebaseNewHeadSHA || p.MergeCommitSHA != attrs[0] {
				t.Fatalf("merge lineage = %v, audit %+v", attrs, p)
			}
			if tc.name == "merged_settles_during_advance" {
				rb.mu.Lock()
				reads := 0
				for _, category := range rb.reads {
					if category == CategoryStageFixupTriggered {
						reads++
					}
				}
				rb.mu.Unlock()
				if reads != 1 {
					t.Fatalf("fix-up trigger reads = %d, want one before advance", reads)
				}
				requireNoFixupWarning(t, sd.s.sampleFixupAdvisory(t.Context(), sd.runID))
			}
		})
	}

	for _, delegated := range []bool{true, false} {
		t.Run(fmt.Sprintf("rerun_delegated_%t", delegated), func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			sd.s.cfg.AuditRepo = &fixupAuditReadback{auditFake: sd.au}
			impl, _, failed := seedFailedRebaseHead(t, sd)
			impl.State = run.StageStatePending
			kind, actor, rule := audit.ActorUser, "github:operator", ""
			if delegated {
				kind, actor, rule = audit.ActorAgent, "operator-agent/campaign", mergeCandidateDelegatedRule
			}
			payload, _ := json.Marshal(map[string]any{"delegated": rule, "concern_ids": []string{},
				"prior_state": "succeeded", "reparked_review_stage_id": sd.review.ID})
			if _, err := sd.au.AppendChained(t.Context(), audit.ChainAppendParams{RunID: sd.runID, StageID: &impl.ID,
				Category: CategoryStageFixupTriggered, ActorKind: &kind, ActorSubject: &actor, Payload: payload}); err != nil {
				t.Fatal(err)
			}
			before := chainLen(sd.au)
			rec := postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true, RerunFailedVerify: true, Reason: rerunReason}, withRebaseOperator)
			got := decodeRebase(t, rec)
			requireRebaseFixup(t, rec, fixupRef{StageID: impl.ID, TriggerSequence: failed + 1, Phase: "queued",
				ActorKind: kind, ActorSubject: actor, Delegated: rule})
			if !got.AlreadyUpToDate || got.NewHeadSHA != rebaseNewHeadSHA || got.MergeCandidateFixupSuperseded != delegated ||
				got.MergeCandidateVerifyRerun != delegated || got.MergeCandidateVerifyTriggered != delegated || impl.State != run.StageStatePending {
				t.Fatalf("unexpected rerun result %+v", got)
			}
			delta := deltaCategories(chainDelta(sd.au, before))
			if !delegated {
				if !strings.Contains(got.MergeCandidateVerifyRefusal, "fishhawk_dispatch_stage") || len(delta) != 1 || delta[0] != CategoryBranchRebased {
					t.Fatalf("operator route refusal = %q, writes %v", got.MergeCandidateVerifyRefusal, delta)
				}
				return
			}
			want := []string{CategoryBranchRebased, CategoryStageFixupSuperseded, CategoryMergeCandidateVerified, CategoryStageMergeCandidateVerifyTriggered}
			if !slices.Equal(delta, want) || got.MergeCandidateVerifyState != mergeCandidateStateInFlight ||
				got.MergeCandidateVerifyStageID != impl.ID.String() || got.MergeCandidateVerifyRefusal != "" {
				t.Fatalf("D6 conversion = %+v, writes %v", got, delta)
			}
			requireNoFixupWarning(t, sd.s.sampleFixupAdvisory(t.Context(), sd.runID))
		})
	}
}

// Pin the order in the operator's message, independent of JSON field order
// and the production advice constant. Keep docs/merge.md in sync.
func requireRESTFixupAdvice(t *testing.T, message, step string) {
	t.Helper()
	if step == "" {
		if strings.Contains(message, "gate-view") || strings.Contains(message, "fixup_") || strings.Contains(message, "--approve") {
			t.Fatalf("unexpected approval advice: %q", message)
		}
		return
	}
	before, _, found := strings.Cut(message, step)
	if !found {
		t.Fatalf("missing recommendation %q: %q", step, message)
	}
	for _, part := range []string{"reread GET /v0/runs/{run_id}/gate-view", "fixup_warning", "fixup_routes",
		"Queued or running fix-ups", "move the head", "Wait", "settle", "refresh", "verify the PR head", "recheck the gate"} {
		_, before, found = strings.Cut(before, part)
		if !found {
			t.Fatalf("missing %q before %q in %q", part, step, message)
		}
	}
}

func TestFixupRESTApprovalAdvice(t *testing.T) {
	for _, tc := range []struct {
		name, fold, reason, next, step string
	}{
		{"absent", "absent", "no_qualifying_approval", "approve_pr", "Approve the pull request"},
		{"dismissed", "dismissed", "approval_dismissed", "approve_pr", "Approve the pull request"},
		{"review_required", "review_required", "review_required", "approve_pr", "Approve the pull request"},
		{"veto", "vetoed", "changes_requested", "dismiss_review", "re-approved"},
		{"veto_permission", "undetermined", "veto_undetermined", "dismiss_review", "re-approved"},
		{"snapshot_error", "undetermined", "snapshot_unreadable", "retry_after", ""},
		{"configuration", "provider_unsupported", "member_of_no_identity_provider", "configure_identity_provider", ""},
	} {
		t.Run("forge_"+tc.name, func(t *testing.T) {
			w, m := newMQEWorld(t)
			spec := faeGateSpecYAML
			if tc.name == "configuration" {
				spec = faeMemberOfSpecYAML
			}
			r := w.faeInline("advice", spec)
			expectedCalls := 1
			approved := mqmReview(1, "carol", "APPROVED", "h1")
			switch tc.name {
			case "absent":
				w.forgeReviews(r, nil)
			case "dismissed":
				w.forgeReviews(r, []string{"carol"}, mqmReview(1, "carol", "DISMISSED", "h1"))
			case "review_required":
				w.forgeReviews(r, []string{"carol"}, approved)
				w.gh.set(func() { w.gh.reviewSnapshot[r.pr].ReviewDecision = "REVIEW_REQUIRED" })
			case "veto", "veto_permission":
				w.forgeReviews(r, []string{"carol", "dave"}, approved, mqmReview(2, "dave", "CHANGES_REQUESTED", "h1"))
				if tc.name == "veto_permission" {
					w.gh.set(func() { w.gh.permStatus["dave"] = http.StatusInternalServerError })
				}
			case "snapshot_error":
				w.gh.set(func() { w.gh.graphQLFail[r.pr] = 5 })
			case "configuration":
				expectedCalls = 0
			}
			rec := w.mergeRun(r)
			msg, d := nmrErr(t, rec.Body.Bytes(), "forge_approval_required")
			detail, ok := d["detail"].(string)
			if rec.Code != http.StatusConflict || d["run_id"] != r.id.String() || d["pr_url"] != r.prURL ||
				d["head_sha"] != "h1" || d["fold"] != tc.fold || d["reason"] != tc.reason || d["next_step"] != tc.next ||
				!ok || detail == "" || len(detail) > forgeApprovalDetailMaxBytes {
				t.Fatalf("unexpected forge refusal %d: %v", rec.Code, d)
			}
			if tc.next == "dismiss_review" && d["veto_reviewer"] != "dave" {
				t.Fatalf("wrong veto reviewer: %v", d)
			}
			if tc.next == "approve_pr" && !strings.Contains(msg, "gh pr review --approve") {
				t.Fatalf("approval command missing: %s", msg)
			}
			if calls := w.gh.snapshotCalls(); calls != expectedCalls {
				t.Fatalf("snapshot calls = %d, want %d", calls, expectedCalls)
			}
			w.requireNothingRecorded(r, m)
			requireRESTFixupAdvice(t, msg, tc.step)
		})
	}

	for _, tc := range []struct {
		name, decision, blockedBy, step string
	}{
		{"review_required", "REVIEW_REQUIRED", "review_required", "gh pr review --approve"},
		{"changes_requested", "CHANGES_REQUESTED", "changes_requested", "re-review"},
		{"pending_checks", "APPROVED", "", ""},
		{"snapshot_error", "REVIEW_REQUIRED", "", ""},
	} {
		t.Run("blocked_"+tc.name, func(t *testing.T) {
			w, m := newMQEWorld(t)
			r := w.faeInline("blocked", mmrSpec(""))
			w.mergeable(r, "blocked")
			w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{ReviewDecision: tc.decision, MergeStateStatus: "BLOCKED"})
			if tc.name == "snapshot_error" {
				w.gh.set(func() { w.gh.graphQLFail[r.pr] = 5 })
			}
			rec := w.mergeRun(r)
			msg, d := nmrErr(t, rec.Body.Bytes(), "merge_checks_pending")
			verdicts := w.rows(r, CategoryMergeVerdictRecorded)
			by, present := d["blocked_by"]
			if rec.Code != http.StatusConflict || d["reason"] != "not_merge_ready" || d["head_sha"] != "h1" || d["mergeable_state"] != "blocked" ||
				d["resumable"] != (tc.blockedBy == "") || present != (tc.blockedBy != "") || (present && by != tc.blockedBy) ||
				len(verdicts) != 1 || d["verdict_sequence"] != float64(verdicts[0].Sequence) || m.inlineCalls() != 0 || w.claims(r) != 0 {
				t.Fatalf("unexpected blocked merge %d: %v, verdicts=%d claims=%d dispatches=%d", rec.Code, d, len(verdicts), w.claims(r), m.inlineCalls())
			}
			if strings.Contains(msg, "waiting will not clear it") != present || w.gh.snapshotCalls() != 1 {
				t.Fatalf("wrong remedy or snapshot count (%d): %s", w.gh.snapshotCalls(), msg)
			}
			requireRESTFixupAdvice(t, msg, tc.step)
		})
	}

	t.Run("delegated_review_required", func(t *testing.T) {
		w := newMQMWorld(t)
		r := w.admqReady("delegated", "h1")
		w.mergeable(r, "blocked")
		w.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{ReviewDecision: "REVIEW_REQUIRED", MergeStateStatus: "BLOCKED"})
		m := &admqMerger{}
		out := w.admqDrive(r, m)
		if out.Acted || m.calls() != 0 || w.claims(r) != 0 || out.MergeNotReady == nil || out.MergeNotReady.Resumable || out.MergeNotReady.BlockedBy != "review_required" {
			t.Fatalf("unexpected delegated outcome %+v", out)
		}
		requireRESTFixupAdvice(t, out.Note, "gh pr review --approve")
	})

	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict_after_verdict_%t", after), func(t *testing.T) {
			w, m := newMQEWorld(t)
			r := w.faeInline("conflict", mmrSpec(""))
			if after {
				// The guard and gate both saw a clean PR. Change the forge
				// before the pinned readiness read, after both responses.
				var reads int
				w.mu.Lock()
				w.onResponse = func(path string) {
					if mqmPullPath.MatchString(path) {
						reads++
						if reads == 2 {
							w.states[r.pr] = "dirty"
						}
					}
				}
				w.mu.Unlock()
			} else {
				w.mergeable(r, "dirty")
			}
			rec := w.mergeRun(r)
			msg, d := nmrErr(t, rec.Body.Bytes(), "merge_conflicting")
			rows := w.rows(r, CategoryMergeVerdictRecorded)
			if rec.Code != http.StatusConflict || w.claims(r) != 0 || m.inlineCalls() != 0 || !strings.Contains(msg, "fishhawk_vouch_commit") ||
				(after && (d["verdict_recorded"] != true || len(rows) != 1 || d["verdict_sequence"] != float64(rows[0].Sequence))) ||
				(!after && (d["verdict_recorded"] != nil || len(rows) != 0)) {
				t.Fatalf("unexpected conflict response %d: %s, verdicts=%d", rec.Code, rec.Body.String(), len(rows))
			}
			requireRESTFixupAdvice(t, msg, "re-approve")
		})
	}

	for _, tc := range []struct{ reason, next string }{
		{"forge_approval_absent", "approve_pr"},
		{"forge_approval_vetoed", "dismiss_review"},
	} {
		t.Run("yield_"+tc.next, func(t *testing.T) {
			w, r := mrYieldWorld(t)
			if tc.next == "dismiss_review" {
				w.gh.set(func() {
					w.gh.reviews[r.pr] = `[{"id":1,"user":{"login":"bob"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-01T00:00:00Z"}]`
				})
				w.forgeReviews(r, []string{"bob"}, mqmReview(1, "bob", "CHANGES_REQUESTED", "y0"))
			}
			rec := w.mergeRun(r)
			w.srv.bgMergeQueuePump.Wait()
			resp := mrDecodeQueued(t, rec)
			entry := w.active(r)
			rows := w.rows(r, CategoryMergeQueueYielded)
			if !resp.Queued || resp.MergeQueued || resp.AnchoredHeadSHA != "y0" || resp.IntentSequence == 0 ||
				entry.MergeIntentAt == nil || entry.MergeIntentSequence != resp.IntentSequence || entry.YieldedAt == nil ||
				entry.YieldReason != tc.reason || len(rows) == 0 || w.payload(rows[0])["next_step"] != tc.next ||
				len(w.rows(r, CategoryMergeVerdictRecorded)) != 0 || !strings.Contains(resp.Message, "Next step: "+tc.next+" (") {
				t.Fatalf("unexpected queued response %+v, entry %+v", resp, entry)
			}
			w.requireMerges(0)
			requireRESTFixupAdvice(t, resp.Message, tc.next)
		})
	}

	for _, tc := range []struct {
		reason, next string
		approval     bool
	}{
		{"forge_approval_absent", "approve_pr", true},
		{"forge_approval_dismissed", "approve_pr", true},
		{"forge_approval_vetoed", "dismiss_review", true},
		{"merge_checks_pending", "retry_after", false},
		{"forge_approval_identity_provider_unconfigured", "configure_identity_provider", false},
		{"merge_checks_red", "retrigger_ci", false},
	} {
		t.Run("promote_"+tc.reason, func(t *testing.T) {
			w := newMQPWorld(t)
			w.f.markYielded(w.d, tc.reason, "private-yield-detail", 0, 0)
			rec := mqpPromote(w.f.srv, w.d.id.String(), promoteBody("unblock"), &promoteOperator)
			msg, d := nmrErr(t, rec.Body.Bytes(), "merge_queue_entry_yielded")
			if rec.Code != http.StatusConflict || d["run_id"] != w.d.id.String() || d["next_step"] != tc.next || d["yield_reason"] != tc.reason ||
				!strings.Contains(msg, "("+tc.next+")") || strings.Contains(rec.Body.String(), "private-yield-detail") {
				t.Fatalf("unexpected promotion refusal %d: %s", rec.Code, rec.Body.String())
			}
			w.unchanged()
			step := ""
			if tc.approval {
				step = tc.next
			}
			requireRESTFixupAdvice(t, msg, step)
		})
	}
}

// parkRebaseParent supplies the ordered park and a live consolidated
// comparison. Parentage is independent of the branch and integration row.
func parkRebaseParent(t *testing.T, sd *rebaseSeed, child bool) *run.Stage {
	t.Helper()
	impl := crImplementStage(t, sd)
	impl.ExecutorKind = run.ExecutorAgent
	sd.review.ExecutorKind = run.ExecutorHuman
	sd.review.State = run.StageStatePending
	acc := &run.Stage{ID: uuid.New(), RunID: sd.runID, Type: run.StageTypeAcceptance, ExecutorKind: run.ExecutorAgent, Sequence: 1, State: run.StageStateAwaitingHostDispatch}
	sd.rr.getStages[acc.ID] = acc
	sd.rr.stagesByRunID[sd.runID] = []*run.Stage{impl, acc, sd.review}
	branch := orchestrator.ConsolidatedBranch(sd.runID)
	sd.stub.headRef = branch
	sd.stub.compareByPair = map[string][]string{rebaseBaseRef + "..." + branch: {rebaseNewHeadSHA}}
	sd.s.cfg.DefaultBranch = defaultbranch.Static(rebaseBaseRef)
	sd.s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: sd.rr, Audit: sd.au}
	if child {
		c := &run.Run{ID: uuid.New(), Repo: "x/y", State: run.StateSucceeded, DecomposedFrom: &sd.runID}
		sd.rr.getRuns[c.ID] = c
		seedMCVRow(sd, nil, "slices_integrated", map[string]any{"consolidated_branch": branch, "child_run_ids": []string{c.ID.String()}})
	}
	return acc
}

func seedRebaseFanIn(sd *rebaseSeed, impl *run.Stage, head, result string) {
	seedMCVRow(sd, &impl.ID, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
		Branch: sd.stub.headRef, BaseRef: rebaseBaseRef, ExpectedHeadSHA: head, Cause: mergeCandidateCauseFanIn, VerifyCommand: mcvCommand, PriorState: string(run.StageStateSucceeded)})
	if result != "" {
		seedMCVRow(sd, &impl.ID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{HeadSHA: head, Cause: mergeCandidateCauseFanIn,
			VerifyCommand: mcvCommand, Result: result, TriggerSequence: int64(chainLen(sd.au))})
	}
}

const rebaseDocHint = " (check server/docs/merge.md, merge-queue.md and docs/api/v0.md, v0.openapi.yaml and the generated site API reference)"

func TestRebaseRunBranch_FirstFanIn(t *testing.T) {
	t.Run("already_passed", testRebasePassedFirstFanIn)
	for _, name := range []string{"server_merge", "flagged_merge", "vouched_hand_merge", "server_merge_retry", "base_classified_failure", "already_unverified", "round_appears_after_route", "layout_changes", "active_entry", "transfer", "no_command", "live_pass", "missing_post_merge_head", "ordinary", "prior_round", "invalid_spec", "tip_changed", "proof_error", "flagged_passed",
		"advance_error", "fenced_state_error", "pass_appears", "fenced_proof_error", "passed_tip_changed"} {
		t.Run(name, func(t *testing.T) {
			performed := name == "server_merge" || name == "flagged_merge" || name == "transfer" || name == "missing_post_merge_head"
			stub := upToDateRebaseStub()
			if performed {
				stub = cleanRebaseStub()
			}
			var sd *rebaseSeed
			if name == "transfer" {
				sd, _ = seedTransferRebase(t, stub, MergeCandidateTransferEnforce, independentClassifier())
			} else {
				sd = seedMCVRebase(t, stub)
			}
			impl := crImplementStage(t, sd)
			acc := parkRebaseParent(t, sd, name != "ordinary")
			q := &mcqFaultStore{activeForRun: func(id uuid.UUID) (mergequeue.Status, bool, error) {
				return mergequeue.Status{Entry: mergequeue.Entry{RunID: id, State: mergequeue.StateLive}}, name == "active_entry", nil
			}}
			sd.s.cfg.MergeQueue = q
			branch := stub.headRef
			flag := name == "flagged_merge" || name == "base_classified_failure" || name == "flagged_passed"
			trigger := true
			want, refusal := mergeCandidateStateInFlight, ""
			if !performed && name != "vouched_hand_merge" && name != "already_unverified" {
				seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{"new_head_sha": rebaseNewHeadSHA})
			}
			switch name {
			case "flagged_merge":
				seedRebaseFanIn(sd, impl, rebasePriorHeadSHA, mergeCandidateResultFailed)
			case "vouched_hand_merge":
				stub.compareByPair[rebasePriorHeadSHA+"..."+rebaseNewHeadSHA] = []string{rebaseBaseAdvance, rebaseNewHeadSHA}
				stub.compareByPair[rebaseBaseRef+"..."+rebaseNewHeadSHA] = []string{rebasePriorHeadSHA, rebaseNewHeadSHA}
				seedMCVRow(sd, nil, "pull_request_opened", map[string]any{"head_sha": rebasePriorHeadSHA})
				seedMCVRow(sd, nil, CategoryOperatorCommitVouched, map[string]any{lineageVouchedSHAField: rebaseNewHeadSHA})
			case "base_classified_failure":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultFailed)
			case "already_unverified":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultNotExecuted)
			case "round_appears_after_route", "layout_changes":
				trigger, want, refusal = false, mergeCandidateStateUnverified, "changed"
				var once sync.Once
				sd.s.cfg.AuditRepo = &rerunHookAudit{auditFake: sd.au, hookCategory: "implement_review_started", afterList: func(ctx context.Context) {
					if stageAdmissionHeldBy(ctx, impl.ID) {
						return
					}
					once.Do(func() {
						if name == "layout_changes" {
							acc.State = run.StageStateRunning
							return
						}
						seedMCVRow(sd, &impl.ID, "implement_review_started", map[string]any{"head_sha": rebasePriorHeadSHA})
					})
				}}
			case "transfer":
				trigger, want = false, mergeCandidateStatePassed
			case "no_command":
				sd.rr.getRuns[sd.runID].WorkflowSpec = []byte(mcvNoVerifySpecYAML)
				trigger, want = false, mergeCandidateStateNotRequired
			case "invalid_spec":
				sd.rr.getRuns[sd.runID].WorkflowSpec = []byte("[")
				trigger, want, refusal = false, "", "invalid workflow spec"
			case "proof_error":
				sd.rr.listRunsErr = errors.New("child lookup failed")
				trigger, want, refusal = false, mergeCandidateStateUnverified, "child lookup failed"
			case "advance_error":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultPassed)
				sd.s.cfg.Orchestrator.Runs = nil
				trigger, want, refusal = false, mergeCandidateStatePassed, "retry plain rebase-branch"
			case "fenced_state_error", "fenced_proof_error":
				sd.s.cfg.AuditRepo = &rerunReadFault{auditFake: sd.au, impl: impl.ID, fault: name}
				trigger, want, refusal = false, mergeCandidateStateUnverified, "state read failed"
				if name == "fenced_proof_error" {
					refusal = "proof unavailable"
				}
			case "pass_appears":
				// A live pass becomes visible after the initial read.
				var once sync.Once
				sd.s.cfg.AuditRepo = &rerunHookAudit{auditFake: sd.au, hookCategory: "implement_review_started", afterList: func(ctx context.Context) {
					once.Do(func() { seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, "") })
				}}
				trigger = false
			case "passed_tip_changed":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultPassed)
				stub.compareByPair[rebaseBaseRef+"..."+branch] = []string{rebasePriorHeadSHA}
				trigger, want, refusal = false, mergeCandidateStatePassed, "tip changed"
			case "tip_changed":
				stub.compareByPair[rebaseBaseRef+"..."+branch] = []string{rebasePriorHeadSHA}
				trigger, want, refusal = false, mergeCandidateStateUnverified, "tip changed"
			case "live_pass":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, "")
				impl.State = run.StageStatePending
				trigger = false
			case "flagged_passed":
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultPassed)
				trigger, want = false, mergeCandidateStatePassed
			case "missing_post_merge_head":
				stub.mergeBody = "{}"
				stub.headSHASeq = nil
				trigger, want, refusal = false, "", "could not be resolved"
			case "ordinary", "prior_round":
				if name == "prior_round" {
					seedMCVRow(sd, &impl.ID, "implement_review_started", map[string]any{"head_sha": rebasePriorHeadSHA})
				}
				trigger, want = false, mergeCandidateStateNotQueued
			}
			before := chainLen(sd.au)
			resp := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true, Reason: rerunReason, RerunFailedVerify: flag}, withRebaseOperator))
			if resp.MergeCandidateVerifyTriggered != trigger || resp.MergeCandidateVerifyState != want ||
				!strings.Contains(resp.MergeCandidateVerifyRefusal, refusal) || (refusal == "" && resp.MergeCandidateVerifyRefusal != "") {
				t.Fatalf("want trigger=%v state=%s refusal containing %q, got %+v"+rebaseDocHint, trigger, want, refusal, resp)
			}
			delta := chainDelta(sd.au, before)
			if (name == "proof_error" || name == "fenced_proof_error") && !strings.Contains(resp.MergeCandidateVerifyRefusal, "retry fishhawk_rebase_run_branch") {
				t.Fatalf("proof read failed without a retry remedy: %s", resp.MergeCandidateVerifyRefusal)
			}
			if flag && name != "base_classified_failure" && !strings.Contains(resp.MergeCandidateVerifyNote, "had no effect") {
				t.Fatalf("ignored flag: %+v", resp)
			}
			if performed && name != "missing_post_merge_head" && !slices.Contains(deltaCategories(delta), CategoryOperatorCommitVouched) {
				t.Fatal("lost merge attribution")
			}
			if name == "vouched_hand_merge" && slices.Contains(deltaCategories(delta), CategoryOperatorCommitVouched) {
				t.Fatal("re-attributed a hand merge")
			}
			if name == "transfer" && !slices.Contains(deltaCategories(delta), CategoryMergeCandidateVerdictTransferred) {
				t.Fatal("missing transfer")
			}
			if want != mergeCandidateStateNotQueued && name != "transfer" && len(q.calls) != 0 {
				t.Fatalf("direct path touched queue: %+v", q.calls)
			}
			mc := mcRows(delta)
			if name == "base_classified_failure" {
				if len(mc) != 2 || !resp.MergeCandidateVerifyRerun || decodeVerified(t, mc[0].Payload).VoidsSequence != int64(before) {
					t.Fatalf("wrong void: %+v", mc)
				}
				mc = mc[1:]
			}
			if name == "pass_appears" {
				if len(mc) != 1 || resp.MergeCandidateVerifyStageID != impl.ID.String() || resp.MergeCandidateVerifyNote != mergeCandidateVerifyTriggeredNote {
					t.Fatalf("lost concurrent live pass: %+v", resp)
				}
				return
			}
			if !trigger {
				if len(mc) != 0 {
					t.Fatalf("unexpected verify writes: %v", deltaCategories(mc))
				}
				return
			}
			var tr mergeCandidateVerifyTrigger
			if len(mc) != 1 || mc[0].Category != CategoryStageMergeCandidateVerifyTriggered || json.Unmarshal(mc[0].Payload, &tr) != nil ||
				tr.Cause != mergeCandidateCauseFanIn || tr.Branch != branch || tr.BaseRef != rebaseBaseRef || tr.ExpectedHeadSHA != rebaseNewHeadSHA ||
				tr.PriorState != "succeeded" || tr.ReparkedReviewStageID != "" || tr.VerifyCommand != mcvCommand || derefString(mc[0].ActorSubject) != "github:ops" ||
				impl.State != run.StageStatePending || acc.State != run.StageStateAwaitingHostDispatch || sd.review.State != run.StageStatePending {
				t.Fatalf("expected one attributed direct D5 start, got %+v %v"+rebaseDocHint, tr, deltaCategories(delta))
			}
			if !performed {
				again := decodeRebase(t, postRebaseBranch(t, sd.s, sd.runID, rebaseBranchRequest{Confirm: true}, withRebaseOperator))
				if again.MergeCandidateVerifyTriggered || again.MergeCandidateVerifyState != mergeCandidateStateInFlight || len(mcRows(chainDelta(sd.au, before+len(delta)))) != 0 {
					t.Fatalf("duplicate: %+v", again)
				}
			}
		})
	}
}

// Count real Advance dispatches. Reacquiring both locks here would wedge
// if rebase kept its marked context or deferred either release.
type rebaseReviewProbe struct {
	o         *orchestrator.Orchestrator
	impl, acc uuid.UUID
	calls     int
}

func (p *rebaseReviewProbe) DispatchConsolidatedReview(ctx context.Context, id uuid.UUID, base, branch string) {
	unlock := p.o.LockStageAdmission(p.impl)
	defer unlock()
	release := p.o.LockStageAdmission(p.acc)
	defer release()
	if !stageAdmissionHeldBy(ctx, p.impl) && !stageAdmissionHeldBy(ctx, p.acc) && base == "main" && branch == orchestrator.ConsolidatedBranch(id) {
		p.calls++
	}
}

func testRebasePassedFirstFanIn(t *testing.T) {
	f, acc := newFirstFanInFixture(t, fanInVerifySpec)
	f.seedRetry(mergeCandidateResultPassed)
	stub := upToDateRebaseStub()
	stub.headSHA, stub.headRef = fanInHead, f.branch
	stub.compareByPair = map[string][]string{"main..." + f.branch: {fanInHead}}
	f.s.cfg.GitHub = newRebaseGitHubClient(t, stub)
	probe := &rebaseReviewProbe{o: f.s.cfg.Orchestrator, impl: f.impl.ID, acc: acc.ID}
	probe.o.ConsolidatedReview = probe
	before := chainLen(f.au)
	for i := 0; i < 2; i++ {
		if i == 1 {
			f.appendRow(&f.impl.ID, "implement_review_started", map[string]any{"head_sha": "older"})
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- postRebaseBranch(t, f.s, f.parent.ID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
		}()
		select {
		case w := <-done:
			resp := decodeRebase(t, w)
			if resp.MergeCandidateVerifyState != mergeCandidateStatePassed || resp.MergeCandidateVerifyRefusal != "" || probe.calls != 1 ||
				len(mcRows(chainDelta(f.au, before))) != 0 || f.state(acc.ID) != run.StageStateAwaitingHostDispatch {
				t.Fatalf("attempt %d: want one unlocked Advance before first start and no verify writes; calls=%d response=%+v"+rebaseDocHint, i, probe.calls, resp)
			}
		case <-time.After(timescale.D(10 * time.Second)):
			t.Fatal("passed-head Advance retained admission lock")
		}
	}
}

type rebaseStartFault struct {
	rerunWindow
	err error
}

func (w rebaseStartFault) StartEntryPass(context.Context, mergequeue.StartEntryPassRequest) (mergequeue.StartEntryPassResult, error) {
	return mergequeue.StartEntryPassResult{}, w.err
}

func TestRebaseRunBranch_VerifyStartRefusals(t *testing.T) {
	for _, name := range []string{"not_at_gate", "window", "store", "window_after_void", "store_after_void"} {
		t.Run(name, func(t *testing.T) {
			afterVoid := strings.HasSuffix(name, "_after_void")
			stub := cleanRebaseStub()
			if afterVoid {
				stub = upToDateRebaseStub()
			}
			sd := seedMCVRebase(t, stub)
			if afterVoid {
				seedFailedRebaseHead(t, sd)
			}
			const private = "private append fault"
			want := "the verify pass could not be started"
			if name == "not_at_gate" {
				crImplementStage(t, sd).State = run.StageStateRunning
				want = "parked at its review gate"
			} else {
				w := rebaseStartFault{rerunWindow: rerunWindow{late: true}, err: errors.New(private)}
				if strings.HasPrefix(name, "window") {
					win := mergequeue.MergeWindow{ID: uuid.New(), PRNumber: 37, Repo: "x/y", BaseRef: "main"}
					w.err = &mergequeue.MergeWindowBarrierError{Window: win}
					want = win.ID.String()
				}
				sd.s.mergeWindows = &mergeWindowCapability{store: w, starter: w}
			}
			req := rebaseBranchRequest{Confirm: true}
			if afterVoid {
				req.RerunFailedVerify, req.Reason = true, rerunReason
			}
			rec := postRebaseBranch(t, sd.s, sd.runID, req, withRebaseOperator)
			why := decodeRebase(t, rec).MergeCandidateVerifyRefusal
			if !strings.Contains(why, want) || strings.Contains(rec.Body.String(), private) ||
				strings.Contains(why, "WAS voided") != afterVoid || afterVoid && strings.Contains(why, "nothing was written") {
				t.Fatalf("want public refusal containing %q, got %q%s", want, why, firstFanInDocHint)
			}
		})
	}
}
