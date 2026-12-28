package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// postVouchCommit posts a vouch-commit request with the given identity
// mutator and JSON body.
func postVouchCommit(t *testing.T, s *Server, runID uuid.UUID, body vouchCommitRequest,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	return postVouchCommitRaw(t, s, runID, raw, withID)
}

// postVouchCommitRaw posts an arbitrary (possibly malformed) body so the
// decode-error path can be exercised.
func postVouchCommitRaw(t *testing.T, s *Server, runID uuid.UUID, raw []byte,
	withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/vouch-commit", bytes.NewReader(raw))
	req.SetPathValue("run_id", runID.String())
	w := httptest.NewRecorder()
	s.handleVouchCommit(w, withID(req))
	return w
}

// withVouchOperator injects an operator fhk_ token identity carrying
// write:stages — the only credential vouch accepts. The shared withAuth
// helper is a scope-less cookie session, which vouch rejects (the binding
// approval condition enforces write:stages UNCONDITIONALLY, with no
// cookie-session bypass), so vouch tests use this scoped injector instead.
func withVouchOperator(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:stages"},
	}))
}

// seedVouchServer wires a server with a run + audit/run repos for the
// vouch handler, returning the server, audit fake, and the run ID.
func seedVouchServer(t *testing.T) (*Server, *auditFake, uuid.UUID) {
	t.Helper()
	runID := uuid.New()
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: uuid.New(), RunID: runID, Type: run.StageTypeImplement}
	s, _, au, _ := newLineageServer(t, nil, runRow, stage)
	return s, au, runID
}

// vouchAudit finds the operator_commit_vouched audit entry, if any.
func vouchAudit(au *auditFake) *audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	for i := range au.appended {
		if au.appended[i].Category == CategoryOperatorCommitVouched {
			return &au.appended[i]
		}
	}
	return nil
}

const vouchedSHA = "abc1230000000000000000000000000000000000"

func TestVouchCommit_HappyPath(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.VouchedSHA != vouchedSHA {
		t.Errorf("vouched_sha = %q, want %q", resp.VouchedSHA, vouchedSHA)
	}
	if resp.RunID != runID.String() {
		t.Errorf("run_id = %q, want %q", resp.RunID, runID)
	}

	a := vouchAudit(au)
	if a == nil {
		t.Fatal("no operator_commit_vouched audit entry written")
	}
	if a.ActorKind == nil || *a.ActorKind != audit.ActorUser {
		t.Errorf("actor kind = %v, want user", a.ActorKind)
	}
	var payload struct {
		RunID      string `json:"run_id"`
		VouchedSHA string `json:"vouched_sha"`
		Reason     string `json:"reason"`
	}
	if err := json.Unmarshal(a.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.VouchedSHA != vouchedSHA {
		t.Errorf("payload vouched_sha = %q, want %q", payload.VouchedSHA, vouchedSHA)
	}
	if payload.Reason != "sync-schemas remediation commit" {
		t.Errorf("payload reason = %q", payload.Reason)
	}
}

func TestVouchCommit_MissingScope(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	withScopeless := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "github:ops", TokenID: "tok-x", Scopes: []string{"read:runs"},
		}))
	}
	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: vouchedSHA, Reason: "x"}, withScopeless)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("insufficient_scope")) {
		t.Errorf("body missing insufficient_scope: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite missing scope")
	}
}

// TestVouchCommit_RunBoundTokenForbidden is the BINDING amendment guard: a
// run-bound mcp:run token is rejected outright (403 run_token_forbidden),
// even for its OWN run — vouching git lineage is an operator action, and an
// agent self-declaring lineage for a commit on its own branch would defeat
// the ADR-035 sole-writer invariant.
func TestVouchCommit_RunBoundTokenForbidden(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	// The run-bound token's subject IS this run's id (its own run), and it
	// even carries write:stages — it must STILL be rejected.
	withOwnRunToken := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "mcp:run:" + runID.String(),
			TokenID: "tok-agent",
			Scopes:  []string{"mcp:read", "write:stages"},
		}))
	}
	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: vouchedSHA, Reason: "x"}, withOwnRunToken)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_token_forbidden")) {
		t.Errorf("body missing run_token_forbidden: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite run-bound token rejection")
	}
}

func TestVouchCommit_EmptySHA(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: "   ", Reason: "x"}, withVouchOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite empty sha")
	}
}

func TestVouchCommit_EmptyReason(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: vouchedSHA, Reason: "  "}, withVouchOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite empty reason")
	}
}

func TestVouchCommit_RunNotFound(t *testing.T) {
	s, au, _ := seedVouchServer(t)

	unknown := uuid.New()
	w := postVouchCommit(t, s, unknown, vouchCommitRequest{SHA: vouchedSHA, Reason: "x"}, withVouchOperator)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("run_not_found")) {
		t.Errorf("body missing run_not_found: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written for an unknown run")
	}
}

// TestVouchCommit_EmptyTokenIDNoScope locks the high-severity fix: an
// authenticated identity with an EMPTY TokenID (the cookie-session shape)
// and no write:stages scope is rejected 403, NOT waved past the scope gate.
// Vouch enforces write:stages unconditionally — there is no cookie-session
// bypass, unlike the sibling reset-branch/waive/retry handlers.
func TestVouchCommit_EmptyTokenIDNoScope(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	withSessionNoScope := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "github:ops", UserID: "u-1", SessionID: "s-1", // empty TokenID, empty Scopes
		}))
	}
	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: vouchedSHA, Reason: "x"}, withSessionNoScope)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("insufficient_scope")) {
		t.Errorf("body missing insufficient_scope: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite empty-TokenID identity without scope")
	}
}

// TestVouchCommit_Unconfigured covers the 503 branch: nil RunRepo/AuditRepo.
func TestVouchCommit_Unconfigured(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"}) // no RunRepo / AuditRepo

	w := postVouchCommit(t, s, uuid.New(), vouchCommitRequest{SHA: vouchedSHA, Reason: "x"}, withVouchOperator)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("vouch_unconfigured")) {
		t.Errorf("body missing vouch_unconfigured: %s", w.Body.String())
	}
}

// TestVouchCommit_MalformedBody covers the decode-error branch: a body that
// is not valid JSON returns 400 validation_failed and writes no audit entry.
func TestVouchCommit_MalformedBody(t *testing.T) {
	s, au, runID := seedVouchServer(t)

	w := postVouchCommitRaw(t, s, runID, []byte("{not json"), withVouchOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("validation_failed")) {
		t.Errorf("body missing validation_failed: %s", w.Body.String())
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite malformed body")
	}
}

// --- E64.14 / #3109: vouch triggers the audit-complete re-post ---

// vouchCheckCreator is a fake auditcheckpublisher.CheckRunCreator recording the
// params of each publish, with an injectable error for the failure path.
type vouchCheckCreator struct {
	mu    sync.Mutex
	calls []forge.CreateCheckRunParams
	err   error
}

func (f *vouchCheckCreator) CreateCheckRun(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, p forge.CreateCheckRunParams) (*forge.CreateCheckRunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	if f.err != nil {
		return nil, f.err
	}
	return &forge.CreateCheckRunResult{ID: 1}, nil
}

// vouchPRStub configures the httptest forge the vouch republish fixture reads
// the run's LIVE pull-request head from (E64.26 / #3129). Zero value serves a
// 200 whose head sha is the fixture's liveHeadSHA.
type vouchPRStub struct {
	// headSHA is the head sha the PR read returns. The fixture defaults it to
	// the vouched sha so a MATCH is the fixture's happy path.
	headSHA string
	// status, when non-zero and not 200, is returned instead of a PR body — the
	// GetPullRequest-error rung of resolveVouchPublishHead.
	status int
}

// vouchRepublishOpts tunes newVouchRepublishServer so each fail-closed rung of
// resolveVouchPublishHead is reachable BY CONSTRUCTION, never by calling the
// control inside the test's own setup.
type vouchRepublishOpts struct {
	pr    vouchPRStub
	graph *vouchProofGraph
	// noInstallation seeds the run row with a nil InstallationID.
	noInstallation bool
	// repoOverride, when non-empty, replaces the parseable "x/y" run repo.
	repoOverride string
	// noPRURL seeds the run row with no pull_request_url.
	noPRURL bool
	// noGitHubClient leaves Config.GitHub nil.
	noGitHubClient bool
	// noPublisher leaves s.auditCheckPublisher nil (the dev/CLI posture).
	noPublisher bool
	// agentHeadSHA, when non-empty, seeds a pull_request artifact on the
	// implement stage carrying {head_sha: agentHeadSHA, pr_number: 7} (the
	// number the run's PullRequestURL names). That is what ACTIVATES rule 5
	// of auditcomplete.ComputeResult against the httptest forge's live head
	// (#3415): without an artifact-recorded head + PR number the gather
	// returns nothing to compare and rule 5 never runs.
	agentHeadSHA string
}

// newVouchPRGitHubClient builds a *githubclient.Client pointed at an httptest
// mux serving GET /repos/{owner}/{repo}/pulls/{number} — the same construction
// shape newRebaseGitHubClient uses, because Config.GitHub is a CONCRETE client
// and the forge must therefore be faked at the HTTP layer.
func newVouchPRGitHubClient(t *testing.T, stub vouchPRStub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, _ *http.Request) {
			if stub.status != 0 && stub.status != http.StatusOK {
				w.WriteHeader(stub.status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","head":{"sha":%q,"ref":"run/branch"},"base":{"ref":"main"}}`,
				stub.headSHA)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL,
		Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}
}

// newVouchRepublishServer wires a vouch server over an autoDriveRepo (which
// supports GetRun + ListStagesForRun, so auditcomplete.ComputeResult runs) with
// an artifact + audit fake and an auditcheckpublisher over the given fake
// creator. It seeds a running run with an implement stage so the recompute has
// a chain to derive, plus an InstallationID + PullRequestURL and a real
// *githubclient.Client serving the PR read, so the E64.26 / #3129 publish bound
// resolves a live head. Returns the server, the audit fake, and the run id.
func newVouchRepublishServer(t *testing.T, creator *vouchCheckCreator) (*Server, *auditFake, uuid.UUID) {
	t.Helper()
	return newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{})
}

// newVouchRepublishServerOpts is newVouchRepublishServer with the knobs each
// publish-bound arm needs.
func newVouchRepublishServerOpts(t *testing.T, creator *vouchCheckCreator, opts vouchRepublishOpts) (*Server, *auditFake, uuid.UUID) {
	t.Helper()
	repo := &autoDriveRepo{driveE2ERepo: &driveE2ERepo{fakeRepo: newFakeRepo()}}
	au := newAuditFake()
	ar := newFakeArtifactRepo()
	stub := opts.pr
	if stub.headSHA == "" && stub.status == 0 {
		// DEFAULT: the live head IS the vouched sha, so the fixture's happy
		// path is a MATCH and the pre-existing republish tests keep passing.
		stub.headSHA = vouchedSHA
	}
	cfg := Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      repo,
		AuditRepo:    au,
		ArtifactRepo: ar,
	}
	if !opts.noGitHubClient {
		cfg.GitHub = newVouchPRGitHubClient(t, stub)
	}
	s := New(cfg)
	runID := uuid.New()
	implID := uuid.New()
	repoSlug := "x/y"
	if opts.repoOverride != "" {
		repoSlug = opts.repoOverride
	}
	runRow := &run.Run{ID: runID, Repo: repoSlug, State: run.StateRunning, InstallationID: instID(99)}
	if opts.noInstallation {
		runRow.InstallationID = nil
	}
	if !opts.noPRURL {
		prURL := "https://github.com/x/y/pull/7"
		runRow.PullRequestURL = &prURL
	}
	stage := &run.Stage{ID: implID, RunID: runID, Type: run.StageTypeImplement}
	if opts.agentHeadSHA != "" {
		// Rule 5 only runs once every non-review stage is TERMINAL (the
		// mid-flight branch returns stage_not_terminal first), so the #3415
		// reproduction needs a succeeded implement stage.
		stage.State = run.StageStateSucceeded
	}
	if g := opts.graph; g != nil {
		runID, runRow = g.run.ID, g.run
		stage.RunID = runID
		g.runs.stagesByRunID = map[uuid.UUID][]*run.Stage{runID: {stage}}
		s.cfg.GitHub, s.cfg.RunRepo, s.cfg.AuditRepo = g.client(), g.runs, g.audit
		au = g.audit.auditFake
	}
	repo.mu.Lock()
	repo.runs[runID] = runRow
	repo.stagesByRun[runID] = []*run.Stage{stage}
	repo.mu.Unlock()
	if opts.agentHeadSHA != "" {
		body, _ := json.Marshal(map[string]any{"head_sha": opts.agentHeadSHA, "pr_number": 7})
		if _, err := ar.Create(context.Background(), artifact.CreateParams{
			StageID: implID, Kind: artifact.KindPullRequest, Content: body,
		}); err != nil {
			t.Fatalf("seed pull_request artifact: %v", err)
		}
	}
	if opts.noPublisher {
		return s, au, runID
	}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      creator,
		Runs:        repo,
		Artifacts:   ar,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	s.auditCheckPublisher = pub
	return s, au, runID
}

// TestVouchCommit_RepublishesAuditCheckAtVouchedHead pins the re-post trigger
// (E64.14 / #3109): a vouch publishes the fishhawk_audit_complete Check Run AT
// the VOUCHED sha (asserted on the recorded head_sha, not merely that a publish
// happened), and reports audit_check_republished:true with no warning.
// Counterfactual c4: deleting the republish call in handleVouchCommit turns this
// RED (zero Check Run creations recorded).
func TestVouchCommit_RepublishesAuditCheckAtVouchedHead(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, _, runID := newVouchRepublishServer(t, creator)

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AuditCheckRepublished {
		t.Error("audit_check_republished = false, want true")
	}
	if resp.AuditCheckRepublishWarning != "" {
		t.Errorf("unexpected republish warning: %q", resp.AuditCheckRepublishWarning)
	}
	creator.mu.Lock()
	defer creator.mu.Unlock()
	if len(creator.calls) != 1 {
		t.Fatalf("check run creations = %d, want 1 (the vouch re-posts)", len(creator.calls))
	}
	if got := creator.calls[0].HeadSHA; got != vouchedSHA {
		t.Errorf("check run head_sha = %q, want the vouched sha %q", got, vouchedSHA)
	}
}

// TestVouchCommit_RepublishFailure_Still200WithWarning pins binding condition 1b:
// a re-post FAILURE does not fail the vouch (still 200, vouch recorded) but is
// VISIBLE — audit_check_republished:false with a non-empty warning naming the
// missing check and the re-invoke retry, rather than being swallowed behind a
// clean success.
func TestVouchCommit_RepublishFailure_Still200WithWarning(t *testing.T) {
	creator := &vouchCheckCreator{err: errBoom}
	s, au, runID := newVouchRepublishServer(t, creator)

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a publish failure must not fail the vouch):\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.AuditCheckRepublished {
		t.Error("audit_check_republished = true on a publish failure, want false")
	}
	if resp.AuditCheckRepublishWarning == "" {
		t.Error("republish warning empty; the failure must be VISIBLE (binding condition 1b)")
	}
	if !strings.Contains(resp.AuditCheckRepublishWarning, "fishhawk_vouch_commit") {
		t.Errorf("warning must name the re-invoke retry path: %q", resp.AuditCheckRepublishWarning)
	}
	// The vouch itself is still recorded despite the re-post failure.
	if vouchAudit(au) == nil {
		t.Error("operator_commit_vouched entry not recorded; the vouch must succeed independently of the re-post")
	}
}

// vouchAuditCount returns how many operator_commit_vouched entries were appended.
func vouchAuditCount(au *auditFake) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for i := range au.appended {
		if au.appended[i].Category == CategoryOperatorCommitVouched {
			n++
		}
	}
	return n
}

// TestVouchCommit_RepeatVouchRetriesRepublish pins binding condition 1c — the
// sanctioned idempotent retry — end to end through handleVouchCommit, which
// diff-only review could not confirm: re-invoking fishhawk_vouch_commit on an
// ALREADY-VOUCHED sha REACHES a second republish attempt (the handler neither
// refuses nor dedups a repeat vouch short of the re-post). The first vouch's
// re-post fails (200, republished:false, warning); the second vouch of the SAME
// sha succeeds (200, republished:true, no warning) and re-fires the Check Run at
// the vouched head. Without a reachable second attempt the documented first-class
// recovery would be unreachable behind a doc claim.
func TestVouchCommit_RepeatVouchRetriesRepublish(t *testing.T) {
	creator := &vouchCheckCreator{err: errBoom}
	s, au, runID := newVouchRepublishServer(t, creator)

	// First vouch: the re-post fails; the vouch still succeeds with a warning.
	w1 := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w1.Code != http.StatusOK {
		t.Fatalf("first vouch status = %d, want 200:\n%s", w1.Code, w1.Body.String())
	}
	var resp1 vouchCommitResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal first: %v", err)
	}
	if resp1.AuditCheckRepublished {
		t.Fatalf("first vouch audit_check_republished = true, want false (re-post failed):\n%s", w1.Body.String())
	}

	// The publisher records only SUCCESSES, so the failed first attempt left the
	// dedup cache empty. The seam recovers; re-invoke the vouch on the SAME sha.
	creator.mu.Lock()
	creator.err = nil
	callsAfterFirst := len(creator.calls)
	creator.mu.Unlock()

	w2 := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "retry the dropped audit-check re-post"}, withVouchOperator)
	if w2.Code != http.StatusOK {
		t.Fatalf("second vouch status = %d, want 200:\n%s", w2.Code, w2.Body.String())
	}
	var resp2 vouchCommitResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal second: %v", err)
	}
	if !resp2.AuditCheckRepublished {
		t.Errorf("second vouch audit_check_republished = false, want true (re-vouch retries the re-post):\n%s", w2.Body.String())
	}
	if resp2.AuditCheckRepublishWarning != "" {
		t.Errorf("second vouch warning non-empty on success: %q", resp2.AuditCheckRepublishWarning)
	}

	creator.mu.Lock()
	defer creator.mu.Unlock()
	// The repeat vouch REACHED a second republish attempt — not refused/deduped.
	if len(creator.calls) <= callsAfterFirst {
		t.Fatalf("check run creations did not increase on re-vouch: %d then %d (repeat vouch never reached the re-post)",
			callsAfterFirst, len(creator.calls))
	}
	if got := creator.calls[len(creator.calls)-1].HeadSHA; got != vouchedSHA {
		t.Errorf("re-vouch check run head_sha = %q, want the vouched sha %q", got, vouchedSHA)
	}
	// Two operator_commit_vouched entries were recorded: the handler does not
	// refuse a repeat vouch of the same sha (which would make 1c unreachable).
	if n := vouchAuditCount(au); n != 2 {
		t.Errorf("operator_commit_vouched entries = %d, want 2 (repeat vouch is not refused)", n)
	}
}

// --- E64.26 / #3129: the publish is BOUND to the run's own live PR head ---

// unrelatedPRHeadSHA is a 40-hex sha standing in for the head of an UNRELATED
// pull request — the commit the pre-#3129 handler would have stamped this run's
// recomputed check state onto. It is a distinct literal, seeded BY
// CONSTRUCTION, so the mismatch fixture never derives its non-matching state by
// calling the control under test.
const unrelatedPRHeadSHA = "def4560000000000000000000000000000000000"

// vouchCreatorCalls snapshots the publisher-seam call count. Every arm below
// asserts on THIS, not merely on the response flag: a skip that nonetheless
// published would show up here and nowhere else.
func vouchCreatorCalls(c *vouchCheckCreator) []forge.CreateCheckRunParams {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]forge.CreateCheckRunParams(nil), c.calls...)
}

// TestVouchCommit_PublishesOnlyAtLivePRHead is the MATCH arm (binding condition
// 3): the vouched sha IS the run's live pull-request head, so the
// fishhawk_audit_complete check is re-posted — exactly ONE publisher-seam call,
// recorded at the vouched sha — and the response reports republished:true with
// no warning.
func TestVouchCommit_PublishesOnlyAtLivePRHead(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr: vouchPRStub{headSHA: vouchedSHA},
	})

	// Neither eligible report names the live head. Only the override can.
	seedRunHeadEntry(au, runID, CategoryAcceptanceScenariosPushed, reportS1, 1)
	seedRunHeadEntry(au, runID, "fixup_pushed", reportF, 2)

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AuditCheckRepublished {
		t.Error("audit_check_republished = false, want true (the vouched sha IS the live head)")
	}
	if resp.AuditCheckRepublishWarning != "" {
		t.Errorf("unexpected warning on the match arm: %q", resp.AuditCheckRepublishWarning)
	}
	calls := vouchCreatorCalls(creator)
	if len(calls) != 1 {
		t.Fatalf("publisher seam calls = %d, want exactly 1", len(calls))
	}
	if got := calls[0].HeadSHA; got != vouchedSHA {
		t.Errorf("check run head_sha = %q, want the vouched sha %q", got, vouchedSHA)
	}
	if vouchAudit(au) == nil {
		t.Error("operator_commit_vouched entry not recorded")
	}
}

// TestVouchCommit_ShaNotLivePRHead_RecordsButSkipsPublish is the MISMATCH arm
// (binding condition 3) and the CENTRAL #3129 control: an operator names a
// commit that is NOT the run's live pull-request head — the head of an
// unrelated PR — and the handler RECORDS the declaration verbatim (still 200,
// operator_commit_vouched present) while publishing NOTHING. Asserted on the
// PUBLISHER SEAM CALL COUNT: zero. The warning names BOTH shas.
//
// COUNTERFACTUAL: deleting the sha-equality comparison in handleVouchCommit's
// publish bound turns this RED with 1 seam call where 0 is expected.
func TestVouchCommit_ShaNotLivePRHead_RecordsButSkipsPublish(t *testing.T) {
	creator := &vouchCheckCreator{}
	// The live head is an UNRELATED commit, seeded by construction.
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr: vouchPRStub{headSHA: unrelatedPRHeadSHA},
	})

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "stamp the check on someone else's PR"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the record is verbatim for ANY sha):\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if calls := vouchCreatorCalls(creator); len(calls) != 0 {
		t.Fatalf("publisher seam calls = %d, want 0 (the check must NEVER be stamped off the run's own head): %+v",
			len(calls), calls)
	}
	if resp.AuditCheckRepublished {
		t.Error("audit_check_republished = true on a mismatch, want false")
	}
	if !strings.Contains(resp.AuditCheckRepublishWarning, vouchedSHA) {
		t.Errorf("warning must name the VOUCHED sha %q: %q", vouchedSHA, resp.AuditCheckRepublishWarning)
	}
	if strings.Contains(resp.AuditCheckRepublishWarning, "naming the live head") || !strings.Contains(resp.AuditCheckRepublishWarning, "Stop") {
		t.Errorf("unsafe head-change advice %q", resp.AuditCheckRepublishWarning)
	}
	if !strings.Contains(resp.AuditCheckRepublishWarning, unrelatedPRHeadSHA) {
		t.Errorf("warning must name the LIVE head %q: %q", unrelatedPRHeadSHA, resp.AuditCheckRepublishWarning)
	}
	// The RECORD is untouched by the bound: the declaration is still durable.
	e := vouchAudit(au)
	if e == nil {
		t.Fatal("operator_commit_vouched entry not recorded; the record must stay verbatim for any sha")
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if got, _ := payload[lineageVouchedSHAField].(string); got != vouchedSHA {
		t.Errorf("recorded %s = %q, want the vouched sha %q", lineageVouchedSHAField, got, vouchedSHA)
	}
}

// TestVouchCommit_UnresolvablePRHead_SkipsPublish is the UNRESOLVABLE arm
// (binding condition 3), one subtest per NAMED fail-closed rung of
// resolveVouchPublishHead. Each asserts the same three things: still 200, the
// declaration recorded, and ZERO publisher-seam calls — publishing at an
// unverified sha is refused, never defaulted to.
//
// COUNTERFACTUAL: deleting the head-resolution guard so an unresolvable head
// falls through to the publish turns every subtest RED on the call count.
func TestVouchCommit_UnresolvablePRHead_SkipsPublish(t *testing.T) {
	cases := []struct {
		name    string
		opts    vouchRepublishOpts
		wantMsg string
	}{
		{"no installation", vouchRepublishOpts{noInstallation: true}, "no installation"},
		{"unparseable repo", vouchRepublishOpts{repoOverride: "not-a-slug"}, "unparseable"},
		{"no pull request url", vouchRepublishOpts{noPRURL: true}, "no tracked pull request"},
		{"no github client wired", vouchRepublishOpts{noGitHubClient: true}, "no GitHub client"},
		{"pull request read failed", vouchRepublishOpts{pr: vouchPRStub{status: http.StatusInternalServerError}}, "read live pull request head failed"},
		{"empty head sha", vouchRepublishOpts{pr: vouchPRStub{headSHA: " "}}, "empty head sha"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			creator := &vouchCheckCreator{}
			s, au, runID := newVouchRepublishServerOpts(t, creator, tc.opts)

			w := postVouchCommit(t, s, runID,
				vouchCommitRequest{SHA: vouchedSHA, Reason: "remediation commit"}, withVouchOperator)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (an unresolvable head must not fail the vouch):\n%s", w.Code, w.Body.String())
			}
			var resp vouchCommitResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if calls := vouchCreatorCalls(creator); len(calls) != 0 {
				t.Fatalf("publisher seam calls = %d, want 0 (fail closed on an unresolvable head): %+v",
					len(calls), calls)
			}
			if resp.AuditCheckRepublished {
				t.Error("audit_check_republished = true on an unresolvable head, want false")
			}
			if !strings.Contains(resp.AuditCheckRepublishWarning, tc.wantMsg) {
				t.Errorf("warning must name the resolution failure %q: %q", tc.wantMsg, resp.AuditCheckRepublishWarning)
			}
			if vouchAudit(au) == nil {
				t.Error("operator_commit_vouched entry not recorded; the record survives a skipped publish")
			}
		})
	}
}

// TestVouchCommit_HeadEqualityIsCaseInsensitive pins the EqualFold
// normalization: an operator pasting the live head in MIXED CASE names the same
// commit, so the publish lands. A raw == comparison fails this test.
func TestVouchCommit_HeadEqualityIsCaseInsensitive(t *testing.T) {
	creator := &vouchCheckCreator{}
	// The forge serves the canonical lowercase spelling; the operator vouches
	// the SAME commit in upper case.
	s, _, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr: vouchPRStub{headSHA: vouchedSHA},
	})
	upper := strings.ToUpper(vouchedSHA)
	if upper == vouchedSHA {
		t.Fatalf("fixture sha %q has no letters to upper-case; the case control would be vacuous", vouchedSHA)
	}

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: upper, Reason: "same commit, pasted upper-case"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if calls := vouchCreatorCalls(creator); len(calls) != 1 {
		t.Fatalf("publisher seam calls = %d, want 1 (a mixed-case spelling is the SAME commit)", len(calls))
	}
	if !resp.AuditCheckRepublished {
		t.Errorf("audit_check_republished = false on a mixed-case spelling of the live head:\n%s", w.Body.String())
	}
}

// vouchNonFullShaCases are the sha spellings the vouch endpoint must refuse:
// anything that is not exactly 40 (SHA-1) or 64 (SHA-256) hex characters.
func vouchNonFullShaCases() []struct{ name, sha string } {
	return []struct{ name, sha string }{
		{"8-char prefix", vouchedSHA[:8]},
		{"7-char prefix", vouchedSHA[:7]},
		{"39-char", vouchedSHA[:39]},
		{"41-char", vouchedSHA + "a"},
		{"40-char with non-hex g", strings.Repeat("g", 40)},
		{"63-char", strings.Repeat("a", 63)},
	}
}

// TestVouchCommit_NonFullSha_RefusedAtVouchTime pins #4435: an abbreviated (or
// otherwise non-full) sha is refused 400 validation_failed BEFORE anything is
// written or published, because rule 5 of fishhawk_audit_complete matches the
// PR head by full sha and an abbreviated record could never clear
// foreign_commit. The live head IS vouchedSHA, so with the guard absent the
// request would proceed to the audit append and return 200; the test reads the
// committed audit state AFTER the call (not just the status) so the deletion
// goes RED on both.
//
// COUNTERFACTUAL: deleting the `!isDeployCommitSHA(sha)` refusal in
// handleVouchCommit turns every subtest RED (200 and one recorded vouch).
func TestVouchCommit_NonFullSha_RefusedAtVouchTime(t *testing.T) {
	for _, tc := range vouchNonFullShaCases() {
		t.Run(tc.name, func(t *testing.T) {
			creator := &vouchCheckCreator{}
			s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
				pr: vouchPRStub{headSHA: vouchedSHA},
			})

			w := postVouchCommit(t, s, runID,
				vouchCommitRequest{SHA: tc.sha, Reason: "non-full paste"}, withVouchOperator)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
			}
			var env errorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal error envelope: %v", err)
			}
			if env.Error.Code != "validation_failed" {
				t.Errorf("error code = %q, want validation_failed", env.Error.Code)
			}
			if got, _ := env.Error.Details["field"].(string); got != "sha" {
				t.Errorf("details.field = %q, want sha", got)
			}
			if got, _ := env.Error.Details["got_length"].(float64); int(got) != len(tc.sha) {
				t.Errorf("details.got_length = %v, want %d", env.Error.Details["got_length"], len(tc.sha))
			}
			for _, want := range []string{"40-character", "64-character", "never by prefix"} {
				if !strings.Contains(env.Error.Message, want) {
					t.Errorf("message must name the full-sha requirement (%q): %s", want, env.Error.Message)
				}
			}
			if n := vouchAuditCount(au); n != 0 {
				t.Errorf("operator_commit_vouched entries = %d, want 0 (a refused sha must write nothing)", n)
			}
			if calls := vouchCreatorCalls(creator); len(calls) != 0 {
				t.Errorf("publisher seam calls = %d, want 0 (a refused sha must publish nothing)", len(calls))
			}
		})
	}
}

// TestVouchCommit_NonFullSha_DetailEchoIsBounded pins that the refused sha is
// echoed back truncated to vouchShaEchoLimit bytes while got_length reports the
// real length.
func TestVouchCommit_NonFullSha_DetailEchoIsBounded(t *testing.T) {
	s, au, runID := seedVouchServer(t)
	long := strings.Repeat("a", 5000)

	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: long, Reason: "x"}, withVouchOperator)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400:\n%s", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error envelope: %v", err)
	}
	if got, _ := env.Error.Details["got"].(string); len(got) != vouchShaEchoLimit {
		t.Errorf("details.got length = %d, want %d", len(got), vouchShaEchoLimit)
	}
	if got, _ := env.Error.Details["got_length"].(float64); int(got) != len(long) {
		t.Errorf("details.got_length = %v, want %d", env.Error.Details["got_length"], len(long))
	}
	if vouchAudit(au) != nil {
		t.Error("audit written despite a non-full sha")
	}
}

// TestVouchCommit_FullSha256_Accepted guards against over-tightening: a 64-hex
// (SHA-256) object name equal to the live head is accepted and recorded.
func TestVouchCommit_FullSha256_Accepted(t *testing.T) {
	sha256 := strings.Repeat("ab12", 16)
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr: vouchPRStub{headSHA: sha256},
	})

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: sha256, Reason: "sha-256 repository"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.VouchedSHA != sha256 {
		t.Errorf("vouched_sha = %q, want %q", resp.VouchedSHA, sha256)
	}
	e := vouchAudit(au)
	if e == nil {
		t.Fatal("operator_commit_vouched entry not recorded for a 64-hex sha")
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if got, _ := payload[lineageVouchedSHAField].(string); got != sha256 {
		t.Errorf("recorded %s = %q, want %q", lineageVouchedSHAField, got, sha256)
	}
	if calls := vouchCreatorCalls(creator); len(calls) != 1 {
		t.Errorf("publisher seam calls = %d, want 1", len(calls))
	}
}

// TestVouchCommit_ShaAcceptanceParity runs the SAME inputs as the MCP tool's
// TestFullObjectName_ShaAcceptanceParity (mcpserver/vouch_test.go) through the
// backend's authoritative predicate, so the duplicated MCP fast-fail predicate
// cannot drift from this one (#4435). Keep the two tables identical.
func TestVouchCommit_ShaAcceptanceParity(t *testing.T) {
	cases := []struct {
		name string
		sha  string
		want bool
	}{
		{"7 hex", strings.Repeat("a", 7), false},
		{"8 hex", strings.Repeat("a", 8), false},
		{"39 hex", strings.Repeat("a", 39), false},
		{"40 hex", strings.Repeat("a", 40), true},
		{"41 hex", strings.Repeat("a", 41), false},
		{"63 hex", strings.Repeat("a", 63), false},
		{"64 hex", strings.Repeat("a", 64), true},
		{"40 non-hex", strings.Repeat("g", 40), false},
		{"40 upper-case hex", strings.Repeat("A", 40), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDeployCommitSHA(tc.sha); got != tc.want {
				t.Errorf("isDeployCommitSHA(%q) = %v, want %v", tc.sha, got, tc.want)
			}
		})
	}
}

// TestVouchCommit_NoPublisherWired_NoWarning pins the arm ORDERING: with no
// publisher wired (the dev/CLI posture) the vouch skips SILENTLY — no publish,
// and critically no warning. Without the nil-publisher arm ordered first, every
// dev-posture vouch would newly emit an unresolvable-head warning about a check
// it was never going to post.
func TestVouchCommit_NoPublisherWired_NoWarning(t *testing.T) {
	creator := &vouchCheckCreator{}
	// noPublisher AND an unresolvable head: if the ordering were dropped, the
	// head-resolution arm would fire and warn.
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		noPublisher: true,
		noPRURL:     true,
	})

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "dev posture vouch"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if calls := vouchCreatorCalls(creator); len(calls) != 0 {
		t.Fatalf("publisher seam calls = %d, want 0 (no publisher is wired)", len(calls))
	}
	if resp.AuditCheckRepublished {
		t.Error("audit_check_republished = true with no publisher wired, want false")
	}
	if resp.AuditCheckRepublishWarning != "" {
		t.Errorf("dev/CLI posture must stay warning-free (arm ordering): %q", resp.AuditCheckRepublishWarning)
	}
	if vouchAudit(au) == nil {
		t.Error("operator_commit_vouched entry not recorded")
	}
}

// --- #3415: the vouched head must not recompute as foreign_commit ---

// agentHeadSHA is the head the implement agent's PR-open artifact recorded —
// the sha the run itself pushed BEFORE the operator's remediation commit.
const agentHeadSHA = "0a9e170000000000000000000000000000000000"

// TestVouchCommit_RepublishedCheckDoesNotFlagVouchedHeadForeign is the
// end-to-end reproduction of #3415, spanning HTTP handler → audit append →
// auditcomplete.ComputeResult (rule 5) → auditcheckpublisher → forge
// CreateCheckRun fake. The run's PR-open artifact records agentHeadSHA; the
// httptest forge serves vouchedSHA as the LIVE PR head (an operator
// remediation commit on top). The operator vouches the live head. The vouch's
// own re-post recomputes audit-complete at that head, and the recomputed Check
// Run must NOT carry foreign_commit: the vouch is exactly the declaration that
// the head is Fishhawk-recorded lineage.
//
// Against the pre-#3415 tree this test is RED: rule 5's known set was built
// from the PR artifact + HeadReportCategoriesByPrecedence only and never read
// operator_commit_vouched, so the re-posted check named the vouched head as
// "not a Fishhawk-recorded commit". Counterfactual: deleting the vouch union
// in auditcomplete.gatherForeignCommitInputs turns it RED the same way.
func TestVouchCommit_RepublishedCheckDoesNotFlagVouchedHeadForeign(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr:           vouchPRStub{headSHA: vouchedSHA},
		agentHeadSHA: agentHeadSHA,
	})

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedSHA, Reason: "sync-schemas remediation commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.AuditCheckRepublished {
		t.Fatalf("audit_check_republished = false, want true; warning=%q", resp.AuditCheckRepublishWarning)
	}
	if vouchAudit(au) == nil {
		t.Fatal("operator_commit_vouched entry not recorded")
	}
	calls := vouchCreatorCalls(creator)
	if len(calls) != 1 {
		t.Fatalf("check run creations = %d, want exactly 1", len(calls))
	}
	if got := calls[0].HeadSHA; got != vouchedSHA {
		t.Errorf("check run head_sha = %q, want the vouched sha %q", got, vouchedSHA)
	}
	for _, field := range []struct{ name, text string }{
		{"OutputSummary", calls[0].OutputSummary},
		{"OutputText", calls[0].OutputText},
	} {
		if strings.Contains(field.text, string(auditcomplete.MissingForeignCommit)) {
			t.Errorf("re-posted check %s flags the VOUCHED head as foreign_commit (#3415):\n%s", field.name, field.text)
		}
	}
}

// TestVouchCommit_UpperCaseSha_RecordedLowercase_ClearsCheck is the #4435
// cross-boundary reproduction of the case variant, spanning HTTP handler →
// audit append → auditcomplete.ComputeResult (rule 5) → auditcheckpublisher →
// forge CreateCheckRun fake. The forge serves the lowercase head; the operator
// vouches the UPPER-CASE spelling of it. The EqualFold publish bound lets the
// re-post run, but rule 5 matches the head by exact string, so the handler must
// record the canonical lowercase sha or the re-posted check flags the vouched
// head as foreign_commit.
//
// COUNTERFACTUAL: turning the `sha = strings.ToLower(sha)` canonicalization
// into a no-op turns this RED on the recorded payload, the response and the
// re-posted check's foreign_commit.
func TestVouchCommit_UpperCaseSha_RecordedLowercase_ClearsCheck(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr:           vouchPRStub{headSHA: vouchedSHA},
		agentHeadSHA: agentHeadSHA,
	})
	upper := strings.ToUpper(vouchedSHA)
	if upper == vouchedSHA {
		t.Fatalf("fixture sha %q has no letters to upper-case; the canonicalization control would be vacuous", vouchedSHA)
	}

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: upper, Reason: "same commit, pasted upper-case"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.VouchedSHA != vouchedSHA {
		t.Errorf("response vouched_sha = %q, want the canonical lowercase %q", resp.VouchedSHA, vouchedSHA)
	}
	e := vouchAudit(au)
	if e == nil {
		t.Fatal("operator_commit_vouched entry not recorded")
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if got, _ := payload[lineageVouchedSHAField].(string); got != vouchedSHA {
		t.Errorf("recorded %s = %q, want the canonical lowercase %q", lineageVouchedSHAField, got, vouchedSHA)
	}
	calls := vouchCreatorCalls(creator)
	if len(calls) != 1 {
		t.Fatalf("check run creations = %d, want exactly 1", len(calls))
	}
	if got := calls[0].HeadSHA; got != vouchedSHA {
		t.Errorf("check run head_sha = %q, want %q", got, vouchedSHA)
	}
	for _, field := range []struct{ name, text string }{
		{"OutputSummary", calls[0].OutputSummary},
		{"OutputText", calls[0].OutputText},
	} {
		if strings.Contains(field.text, string(auditcomplete.MissingForeignCommit)) {
			t.Errorf("re-posted check %s flags the upper-case-vouched head as foreign_commit (#4435):\n%s", field.name, field.text)
		}
	}
}

// TestVouchCommit_RepublishedCheckStillFlagsUnvouchedForeignHead is the
// fail-closed control for #3415: the exemption is keyed to the VOUCHED sha,
// not to "a vouch exists". The live head is vouchedSHA but the operator
// vouches an unrelated third sha, so (a) the publish bound takes the MISMATCH
// arm (no Check Run posted) and (b) a direct auditcomplete.ComputeResult over
// the same deps still reports foreign_commit for the live head — the vouched
// sha is now KNOWN, but the live head is not.
func TestVouchCommit_RepublishedCheckStillFlagsUnvouchedForeignHead(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		pr:           vouchPRStub{headSHA: vouchedSHA},
		agentHeadSHA: agentHeadSHA,
	})

	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: unrelatedPRHeadSHA, Reason: "vouching the wrong commit"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.AuditCheckRepublished {
		t.Error("audit_check_republished = true, want false (vouched sha is not the live head)")
	}
	if vouchAudit(au) == nil {
		t.Fatal("operator_commit_vouched entry not recorded")
	}
	if calls := vouchCreatorCalls(creator); len(calls) != 0 {
		t.Fatalf("check run creations = %d, want 0 (mismatch arm skips the publish)", len(calls))
	}

	res, err := auditcomplete.ComputeResult(context.Background(), runID, s.auditCompleteDeps())
	if err != nil {
		t.Fatalf("ComputeResult: %v", err)
	}
	var foreign *auditcomplete.MissingItem
	for i := range res.Missing {
		if res.Missing[i].Kind == auditcomplete.MissingForeignCommit {
			foreign = &res.Missing[i]
		}
	}
	if foreign == nil {
		t.Fatalf("live head %s is UNVOUCHED and must still be foreign_commit; missing=%+v", vouchedSHA[:7], res.Missing)
	}
	if !strings.Contains(foreign.Detail, unrelatedPRHeadSHA[:7]) {
		t.Errorf("foreign_commit detail should list the vouched sha %s as known: %s", unrelatedPRHeadSHA[:7], foreign.Detail)
	}
}

// The handler, audit callbacks and stub.Transport all run synchronously.
// Expose the precise instant at which the declaration becomes durable.
type handPublishAudit struct {
	*vouchEvidenceAudit
	after func(context.Context)
}

func (a handPublishAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	row, err := a.vouchEvidenceAudit.AppendChained(ctx, p)
	if err == nil && p.Category == CategoryOperatorCommitVouched {
		a.after(ctx)
	}
	return row, err
}

func TestVouchCommit_HandBaseMergePublishBound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stop    int
		advance bool
		outcome string
	}{
		{"compare-error-push", proofBaseRead, false, "moved"},
		{"expiry-push", proofBaseRead, false, "moved"},
		{"ordinary-compare-push", proofAheadRead, false, "moved"},
		{"ordinary-ledger-push", proofAheadRead, false, "moved"},
		{"ordinary-gap-push", proofCommitRead, false, "moved"},
		{"moved-at-final-read", finalVouchRead, false, "moved"},
		{"push-after-stamp", finalVouchRead, true, "moved"},
		{"ordinary-move-on-last-ledger-read", 4, false, "moved"},
		{"refresh-error", proofCommitRead, false, "unresolved"},
		{"refresh-empty", proofCommitRead, false, "unresolved"},
		{"refresh-malformed", proofCommitRead, false, "unresolved"},
		{"refresh-timeout", proofCommitRead, false, "unresolved"},
		{"refresh-expired-with-head", proofCommitRead, false, "unresolved"},
		{"refresh-cancelled-with-head", proofCommitRead, false, "cancelled"},
		{"refresh-after-success-error", finalVouchRead, true, "unresolved"},
		{"stable-success", finalVouchRead, true, "post"},
		{"stable-refusal", proofCommitRead, false, "post"},
		{"refresh-after-ordinary-error", proofAheadRead, false, "post"},
		{"stable-after-expiry", proofBaseRead, false, "post"},
		{"nil-publisher", finalVouchRead, true, "silent"},
		{"cancelled-reuse", 4, true, "cancelled"},
		{"pinned-refresh", finalVouchRead, true, "post"},
		{"pinned-reread", finalVouchRead, true, "post"},
		{"untracked-query", 0, false, "unresolved"},
		{"early-refusal", 0, false, "post"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			switch tc.name {
			case "early-refusal": // no prior
			case "untracked-query":
				*g.run.PullRequestURL = evidenceURL + "?next=/pull/7"
				seedHandVouch(t, g, true)
			default:
				seedHandVouch(t, g, true)
			}
			if tc.name == "ordinary-move-on-last-ledger-read" || tc.name == "cancelled-reuse" {
				g.ahead.ids = []string{proofV}
			} else if tc.stop == proofCommitRead {
				g.parents = []string{proofA}
			}
			if strings.Contains(tc.name, "expiry") || tc.name == "refresh-timeout" || tc.name == "refresh-expired-with-head" {
				shortHandDeadline(t)
			}
			creator := &vouchCheckCreator{}
			if tc.outcome == "silent" {
				creator = nil
			}
			s := handVouchServer(t, g, creator)
			request, cancel := context.WithCancel(t.Context())
			defer cancel()
			var probeDeadline time.Time
			var events []string
			durable := false
			s.cfg.AuditRepo = handPublishAudit{g.audit, func(ctx context.Context) {
				if ctx.Err() != nil || request.Err() != nil || len(g.audit.snapshot(g.run.ID, CategoryOperatorCommitVouched)) != 1 {
					t.Errorf("append did not use a live request: %v", ctx.Err())
				}
				if _, bounded := ctx.Deadline(); bounded {
					t.Error("probe deadline leaked into append")
				}
				if len(g.calls) != tc.stop {
					t.Errorf("append after %v, want %d proof calls", g.calls, tc.stop)
				}
				durable = true
				events = append(events, "append")
				switch tc.name {
				case "push-after-stamp":
					g.last.HeadSHA = proofX
				case "cancelled-reuse":
					cancel()
				case "pinned-refresh":
					*g.run.PullRequestURL = "https://github.com/example/widget/pull/7"
				}
			}}
			g.audit.onRead = func(id uuid.UUID, cat string, rows []*audit.Entry) ([]*audit.Entry, error) {
				if durable && cat == "acceptance_skipped_out_of_scope" {
					events = append(events, "compute")
				}
				if !durable && id == g.child.ID && cat == CategoryOperatorCommitVouched {
					switch tc.name {
					case "ordinary-ledger-push":
						g.last.HeadSHA = proofX
						return rows, errors.New("SENTINEL ledger")
					case "ordinary-move-on-last-ledger-read":
						g.last.HeadSHA = proofX
					}
				}
				return rows, nil
			}
			g.onRequest = func(w http.ResponseWriter, r *http.Request, n int) bool {
				deadline, bounded := r.Context().Deadline()
				if !bounded {
					t.Errorf("unbounded read %d", n)
				}
				if durable {
					events = append(events, "refresh")
					if !deadline.After(probeDeadline) || request.Err() != nil || r.Context().Err() != nil || r.PathValue("rest") != "pulls/5943" {
						t.Errorf("refresh %s, deadline %v after %v, request=%v", r.URL.Path, deadline, probeDeadline, request.Err())
					}
					switch tc.name {
					case "refresh-error", "refresh-after-success-error":
						http.Error(w, "SENTINEL "+tc.name, 500)
						return true
					case "refresh-empty":
						g.last.HeadSHA = ""
					case "refresh-malformed":
						g.last.HeadSHA = "SENTINEL-malformed"
					case "refresh-timeout":
						expireHandRead(t, r.Context())
						http.Error(w, "SENTINEL timeout", 500)
						return true
					case "refresh-expired-with-head":
						expireHandRead(t, r.Context())
					case "refresh-cancelled-with-head":
						cancel()
					}
					return false
				}
				if n == 1 {
					probeDeadline = deadline
				}
				if deadline != probeDeadline {
					t.Errorf("probe deadline changed on read %d", n)
				}
				if n == tc.stop {
					switch tc.name {
					case "compare-error-push", "ordinary-compare-push":
						g.last.HeadSHA = proofX
						http.Error(w, "SENTINEL "+tc.name, 500)
						return true
					case "expiry-push", "stable-after-expiry":
						expireHandRead(t, r.Context())
						if tc.name == "expiry-push" {
							g.last.HeadSHA = proofX
						}
						http.Error(w, "SENTINEL "+tc.name, 500)
						return true
					case "refresh-after-ordinary-error":
						http.Error(w, "SENTINEL ordinary", 500)
						return true
					case "ordinary-gap-push", "moved-at-final-read":
						g.last.HeadSHA = proofX
					}
				}
				if n == proofReread && tc.name == "pinned-reread" {
					*g.run.PullRequestURL = "https://github.com/example/widget/pull/7"
				}
				if n == finalVouchRead && r.PathValue("rest") != "pulls/5943" {
					t.Errorf("changed PR on final read: %s", r.URL.Path)
				}
				return false
			}
			resp := postHandVouch(t, s, g, tc.advance, func(r *http.Request) *http.Request { return withVouchOperator(r.WithContext(request)) })
			var calls []forge.CreateCheckRunParams
			if creator != nil {
				calls = vouchCreatorCalls(creator)
			}
			warning := resp.AuditCheckRepublishWarning
			want := []string{"append", "refresh"}
			if tc.name == "cancelled-reuse" || tc.name == "nil-publisher" || tc.name == "untracked-query" {
				want = want[:1]
			}
			if tc.outcome == "post" {
				want = append(want, "compute")
			}
			t.Logf("events=%v posts=%d warning=%q", events, len(calls), warning)
			if !slices.Equal(events, want) {
				t.Errorf("events = %v, want %v", events, want)
			}
			if strings.Contains(warning+resp.RecordedHeadAdvanceNote, "SENTINEL") || strings.Contains(warning, "naming the live head") {
				t.Errorf("unsafe response %+v", resp)
			}
			if tc.outcome == "post" {
				if len(calls) != 1 || calls[0].HeadSHA != proofV || !resp.AuditCheckRepublished || warning != "" {
					t.Errorf("post = %v, response %+v", calls, resp)
				}
				return
			}
			if len(calls) != 0 || resp.AuditCheckRepublished {
				t.Errorf("stale publish: %v warning=%q", calls, warning)
			}
			switch tc.outcome {
			case "moved":
				if !strings.Contains(warning, proofV) || !strings.Contains(warning, proofX) || !strings.Contains(warning, "Stop") {
					t.Errorf("missing head change: %q", warning)
				}
			case "unresolved":
				if !strings.Contains(warning, "could not be resolved") || !strings.Contains(warning, "same authorized live head") {
					t.Errorf("missing resolution warning: %q", warning)
				}
			case "cancelled":
				if !strings.Contains(warning, "request ended") {
					t.Errorf("missing cancellation warning: %q", warning)
				}
			case "silent":
				if warning != "" {
					t.Errorf("warning without publisher: %q", warning)
				}
			}
		})
	}
	t.Run("retry-at-recorded-head", func(t *testing.T) {
		g := newVouchProofGraph(40)
		seedHandVouch(t, g, true)
		creator := &vouchCheckCreator{err: errors.New("SENTINEL failed post")}
		s := handVouchServer(t, g, creator)
		first := postHandVouch(t, s, g, true, withVouchOperator)
		if first.AuditCheckRepublished || strings.Contains(first.AuditCheckRepublishWarning, "SENTINEL") || !strings.Contains(first.AuditCheckRepublishWarning, "same authorized live head") {
			t.Errorf("unsafe failed-post response: %+v", first)
		}
		creator.mu.Lock()
		creator.err = nil
		creator.mu.Unlock()
		retry := postHandVouch(t, s, g, false, withVouchOperator)
		again := postHandVouch(t, s, g, false, withVouchOperator)
		calls := vouchCreatorCalls(creator)
		if !retry.AuditCheckRepublished || retry.AuditCheckRepublishWarning != "" || !strings.Contains(retry.RecordedHeadAdvanceNote, "already") || again.AuditCheckRepublished || again.AuditCheckRepublishWarning != "" || len(calls) != 2 || calls[0].HeadSHA != proofV || calls[1].HeadSHA != proofV || g.prReads != 5 {
			t.Errorf("retry=%+v repeat=%+v posts=%v PR reads=%d", retry, again, calls, g.prReads)
		}
		checkHandWalks(t, s, g, proofV, true)
	})
}
