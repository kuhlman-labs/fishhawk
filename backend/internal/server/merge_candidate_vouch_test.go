package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// --- ADR-090 D8 Amendment 1 (#4368): the operator-vouched head probe -------
//
// Every arm drives the REAL mergeCandidateVerifyState on an mcGateFixture (a
// fully probeable run: GitHub stub, installation, repo, PR url) whose stub
// serves per-pair compares, so the probe's forge reads, its reference-head
// choice and its decision are all on the path.

const (
	// mcvGatedHead is P: a runner-gated (pull_request_opened) head.
	mcvGatedHead = "3333333333333333333333333333333333333333"
	// mcvBaseCommit1/2 are commits the base contains and P lacks.
	mcvBaseCommit1 = "4444444444444444444444444444444444444444"
	mcvBaseCommit2 = "5555555555555555555555555555555555555555"
	// mcvNewerVerified is V2: a head a passed merge-candidate verdict (or a
	// transfer) covers, newer on the chain than P.
	mcvNewerVerified = "6666666666666666666666666666666666666666"
	// mcvOperatorMerge is M: an operator merge of the base, vouched, never
	// verified.
	mcvOperatorMerge = "7777777777777777777777777777777777777777"
)

func compareKey(base, head string) string { return base + "..." + head }

// seedVouchedHeadOnGated seeds the #4293 chain shape: the implement PR opened
// at P (runner-gated), then an operator vouch for the live head mcvHead.
func seedVouchedHeadOnGated(f *mcvFixture) {
	f.appendRow(nil, "pull_request_opened", map[string]any{"head_sha": mcvGatedHead})
	f.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
}

// vouchedBaseMergeCompares is an operator merge of the base: P...head carries
// base commits b1/b2 that main...head (the branch-only commits) does not.
func vouchedBaseMergeCompares() map[string][]string {
	return map[string][]string{
		compareKey(mcvGatedHead, mcvHead): {mcvBaseCommit1, mcvBaseCommit2, mcvHead},
		compareKey(mcvBaseRef, mcvHead):   {mcvGatedHead, mcvHead},
	}
}

// vouchedEditCompares is D8's canonical case: a non-merge operator edit on top
// of P — everything P...head carries is branch-only.
func vouchedEditCompares() map[string][]string {
	return map[string][]string{
		compareKey(mcvGatedHead, mcvHead): {mcvHead},
		compareKey(mcvBaseRef, mcvHead):   {mcvGatedHead, mcvHead},
	}
}

// capShas returns n distinct synthetic SHAs.
func capShas(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("cap%037d", i)
	}
	return out
}

func (g *mcGateFixture) mutateRun(mut func(r *run.Run)) {
	g.repo.mu.Lock()
	defer g.repo.mu.Unlock()
	mut(g.repo.runs[g.runID])
}

func TestClassifyVouchedHead(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(g *mcGateFixture)
		wantState string
		wantCause string
		wantErr   bool
		check     func(t *testing.T, g *mcGateFixture)
	}{
		{
			name: "vouched base merge on a runner-gated head",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedBaseMergeCompares()
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
			check: func(t *testing.T, g *mcGateFixture) {
				// Direction: the reference compare is <verified>...<head> and the
				// branch-only compare is <base ref>...<head>, never head...base.
				want := []string{compareKey(mcvGatedHead, mcvHead), compareKey(mcvBaseRef, mcvHead)}
				if !slices.Equal(g.gh.compareKeys, want) {
					t.Errorf("compare keys = %v, want %v", g.gh.compareKeys, want)
				}
			},
		},
		{
			name: "D8 non-merge operator edit",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
			},
			wantState: mergeCandidateStateNotRequired,
		},
		{
			// The reference is the newest VERIFIED head (P), not head^1 (M): M
			// was never verified, so the base commits it brought in still count.
			// A head^1 reference would read M...E = [E] → not_required.
			name: "operator merge then a vouched edit on top",
			setup: func(g *mcGateFixture) {
				g.appendRow(nil, "pull_request_opened", map[string]any{"head_sha": mcvGatedHead})
				g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvOperatorMerge})
				g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
				g.gh.compares = map[string][]string{
					compareKey(mcvGatedHead, mcvHead):     {mcvBaseCommit1, mcvOperatorMerge, mcvHead},
					compareKey(mcvBaseRef, mcvHead):       {mcvGatedHead, mcvOperatorMerge, mcvHead},
					compareKey(mcvOperatorMerge, mcvHead): {mcvHead},
				}
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			name: "a newer passed verdict head is the reference",
			setup: func(g *mcGateFixture) {
				g.appendRow(nil, "pull_request_opened", map[string]any{"head_sha": mcvGatedHead})
				g.seedVerdict(mcvNewerVerified, mergeCandidateResultPassed)
				g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
				g.gh.compares = map[string][]string{
					compareKey(mcvGatedHead, mcvHead):     {mcvBaseCommit1, mcvNewerVerified, mcvHead},
					compareKey(mcvNewerVerified, mcvHead): {mcvHead},
					compareKey(mcvBaseRef, mcvHead):       {mcvGatedHead, mcvNewerVerified, mcvHead},
				}
			},
			wantState: mergeCandidateStateNotRequired,
		},
		{
			// Only a PASSED verdict verifies a tree: a newer failed verdict head
			// is not a reference, so the reference stays P.
			name: "a failed verdict head is not a reference",
			setup: func(g *mcGateFixture) {
				g.appendRow(nil, "pull_request_opened", map[string]any{"head_sha": mcvGatedHead})
				g.seedVerdict(mcvNewerVerified, mergeCandidateResultFailed)
				g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
				g.gh.compares = map[string][]string{
					compareKey(mcvGatedHead, mcvHead):     {mcvBaseCommit1, mcvNewerVerified, mcvHead},
					compareKey(mcvNewerVerified, mcvHead): {mcvHead},
					compareKey(mcvBaseRef, mcvHead):       {mcvGatedHead, mcvNewerVerified, mcvHead},
				}
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			// Exclude-self: H's own passed verdict must not become its reference
			// (H...H is empty, which would read not_required).
			name: "a passed verdict for the head itself reads passed",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.seedVerdict(mcvHead, mergeCandidateResultPassed)
				g.gh.compares = vouchedBaseMergeCompares()
			},
			wantState: mergeCandidateStatePassed, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			name: "no verified reference head fails closed",
			setup: func(g *mcGateFixture) {
				g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
				g.gh.compares = vouchedEditCompares()
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			// Both compares return the SAME 250 SHAs, so the set difference is
			// empty: only the cap guard yields base_advance.
			name: "a compare at the 250-commit cap fails closed",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				same := capShas(vouchProbeCompareCap)
				g.gh.compares = map[string][]string{
					compareKey(mcvGatedHead, mcvHead): same,
					compareKey(mcvBaseRef, mcvHead):   same,
				}
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			name: "an empty PR base ref fails closed",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.gh.baseRef = ""
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			name: "enforce mode: a transferred head is the reference",
			setup: func(g *mcGateFixture) {
				g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferEnforce
				seedVouchedOnTransfer(g)
			},
			wantState: mergeCandidateStateNotRequired,
		},
		{
			// The same transfer row in shadow mode is ignored (the rollback
			// contract), so the reference falls back to P.
			name: "shadow mode: a transferred head is ignored",
			setup: func(g *mcGateFixture) {
				g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferShadow
				seedVouchedOnTransfer(g)
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			// A transfer row with no from_head is malformed (the verdict read
			// ignores it too), so it is not a reference even in enforce mode.
			name: "enforce mode: a transfer with no from_head is ignored",
			setup: func(g *mcGateFixture) {
				g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferEnforce
				seedVouchedOnTransfer(g)
				g.au.mu.Lock()
				for i := range g.au.appended {
					if g.au.appended[i].Category == CategoryMergeCandidateVerdictTransferred {
						g.au.appended[i].Payload = []byte(`{"from_head":"","to_head":"` + mcvNewerVerified + `"}`)
					}
				}
				g.au.mu.Unlock()
			},
			wantState: mergeCandidateStateUnverified, wantCause: mergeCandidateCauseBaseAdvance,
		},
		{
			name: "PR read error is returned",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.gh.prStatus = http.StatusInternalServerError
			},
			wantErr: true,
		},
		{
			name: "reference compare error is returned",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.gh.compareStatusByKey = map[string]int{compareKey(mcvGatedHead, mcvHead): http.StatusInternalServerError}
			},
			wantErr: true,
		},
		{
			name: "branch-only compare error is returned",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.gh.compareStatusByKey = map[string]int{compareKey(mcvBaseRef, mcvHead): http.StatusInternalServerError}
			},
			wantErr: true,
		},
		{
			// The D8-edit fixture reads not_required with no later verdict read,
			// so the reference-head read is the only merge_candidate_verified
			// read on the path.
			name: "merge_candidate_verified read error is returned",
			setup: func(g *mcGateFixture) {
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.au.listByCategoryErrCategory = CategoryMergeCandidateVerified
			},
			wantErr: true,
		},
		{
			name: "enforce-mode transfer read error is returned",
			setup: func(g *mcGateFixture) {
				g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferEnforce
				seedVouchedHeadOnGated(g.mcvFixture)
				g.gh.compares = vouchedEditCompares()
				g.au.listByCategoryErrCategory = CategoryMergeCandidateVerdictTransferred
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			tc.setup(g)
			got, err := g.s.mergeCandidateVerifyState(context.Background(), g.runRow(t), mcvHead)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("state = %+v, err = nil; want the read error returned (fail closed)", got)
				}
				if got.State != "" {
					t.Errorf("state = %q alongside an error, want none", got.State)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got.State != tc.wantState || got.Cause != tc.wantCause {
				t.Errorf("state = %+v, want state %q cause %q", got, tc.wantState, tc.wantCause)
			}
			if tc.check != nil {
				tc.check(t, g)
			}
		})
	}

	// D7: a deployment that cannot probe keeps the pre-amendment exemption.
	// The stub would answer base_advance if the probe ran, so not_required
	// plus zero compare calls proves the probe never ran.
	cannotProbe := map[string]func(g *mcGateFixture){
		"no GitHub client":    func(g *mcGateFixture) { g.s.cfg.GitHub = nil },
		"no installation":     func(g *mcGateFixture) { g.mutateRun(func(r *run.Run) { r.InstallationID = nil }) },
		"unparseable repo":    func(g *mcGateFixture) { g.mutateRun(func(r *run.Run) { r.Repo = "no-slash" }) },
		"no pull request url": func(g *mcGateFixture) { g.mutateRun(func(r *run.Run) { r.PullRequestURL = nil }) },
	}
	for name, mut := range cannotProbe {
		t.Run("cannot probe: "+name, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			seedVouchedHeadOnGated(g.mcvFixture)
			g.gh.compares = vouchedBaseMergeCompares()
			mut(g)
			got, err := g.s.mergeCandidateVerifyState(context.Background(), g.runRow(t), mcvHead)
			if err != nil {
				t.Fatalf("err = %v, want the D7 fallback", err)
			}
			if got.State != mergeCandidateStateNotRequired || got.Cause != "" {
				t.Errorf("state = %+v, want not_required (D7 fallback)", got)
			}
			if g.gh.compareCalls != 0 {
				t.Errorf("compare calls = %d, want 0 (the probe must not run)", g.gh.compareCalls)
			}
		})
	}
}

// seedVouchedOnTransfer seeds P, a transfer of P's verdict to V2, and a vouch
// for the live head; V2...head is clean while P...head carries base commits.
func seedVouchedOnTransfer(g *mcGateFixture) {
	g.appendRow(nil, "pull_request_opened", map[string]any{"head_sha": mcvGatedHead})
	g.appendRow(nil, CategoryMergeCandidateVerdictTransferred, mergeCandidateTransferPayload{
		FromHead: mcvGatedHead, ToHead: mcvNewerVerified, Cause: mergeCandidateCauseBaseAdvance,
	})
	g.appendRow(nil, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": mcvHead})
	g.gh.compares = map[string][]string{
		compareKey(mcvGatedHead, mcvHead):     {mcvBaseCommit1, mcvNewerVerified, mcvHead},
		compareKey(mcvNewerVerified, mcvHead): {mcvHead},
		compareKey(mcvBaseRef, mcvHead):       {mcvGatedHead, mcvNewerVerified, mcvHead},
	}
}

// TestBringsInBaseCommits pins the set difference's direction: a commit the
// head has and the verified head lacks counts only when it is NOT branch-only.
func TestBringsInBaseCommits(t *testing.T) {
	if !bringsInBaseCommits([]string{"b1", "h"}, []string{"h"}) {
		t.Error("b1 is in sinceVerified and not branch-only: want true")
	}
	if bringsInBaseCommits([]string{"h"}, []string{"p", "h"}) {
		t.Error("every sinceVerified commit is branch-only: want false")
	}
	if bringsInBaseCommits(nil, []string{"p"}) {
		t.Error("an empty sinceVerified brings in nothing: want false")
	}
}

// TestNewestVerifiedHead_ReadErrorsAreReturned calls the reference-head read
// directly: through mergeCandidateVerifyState a swallowed read error would be
// masked (no reference fails closed to base_advance, and the verdict read that
// follows hits the same injected error), so only the direct call isolates
// each category's error return.
func TestNewestVerifiedHead_ReadErrorsAreReturned(t *testing.T) {
	categories := append(append([]string(nil), mergeCandidateRunnerGatedCategories...),
		CategoryMergeCandidateVerified, CategoryMergeCandidateVerdictTransferred)
	for _, cat := range categories {
		t.Run(cat, func(t *testing.T) {
			g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
			g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferEnforce
			seedVouchedOnTransfer(g)
			g.au.listByCategoryErrCategory = cat
			ref, err := g.s.newestVerifiedHead(context.Background(), g.runID, mcvHead)
			if err == nil {
				t.Fatalf("ref = %q, err = nil; want the %s read error returned", ref, cat)
			}
		})
	}
	t.Run("no error reads the newest verified head", func(t *testing.T) {
		g := newMCGateFixture(t, mcvUndelegatedSpecYAML)
		g.s.cfg.MergeCandidateTransfer.Mode = MergeCandidateTransferEnforce
		seedVouchedOnTransfer(g)
		ref, err := g.s.newestVerifiedHead(context.Background(), g.runID, mcvHead)
		if err != nil || ref != mcvNewerVerified {
			t.Fatalf("ref = %q err = %v, want %s", ref, err, mcvNewerVerified)
		}
	})
}

// The vouch probe is separate from candidate classification. Share the same
// parent audit, graph and wire faults with the HTTP vouch tests. No listener
// or forge credentials are needed.
const (
	proofV = "4d9b193c00000000000000000000000000000000"
	proofA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	proofB = "bbaabbaa00000000000000000000000000000000"
	proofT = "ddccddcc00000000000000000000000000000000"
	proofX = "ffffffffffffffffffffffffffffffffffffffff"
)

type proofCompareReply struct {
	ids    []string
	status int
	raw    string
}

type vouchProofGraph struct {
	*vouchEvidenceFixture
	prior, vouched, trustedRef            string
	first, last                           forge.PullRequest
	object, tree                          string
	parents                               []string
	firstTip, lastTip                     string
	commitStatus, refStatus, rereadStatus int
	behind, ahead, base                   proofCompareReply
	witness, earlier                      map[string]any

	mu                sync.Mutex
	calls             []string
	prReads, refReads int
	onRequest         func(http.ResponseWriter, *http.Request, int) bool
	onEvidence        func(context.Context, string) error
}

func newVouchProofGraph(width int) *vouchProofGraph {
	f := newVouchEvidenceFixture()
	id := func(sha string) string { return sha + strings.Repeat("0", width-len(sha)) }
	p, v, a, b, tip := id(evidenceMerge), id(proofV), id(proofA), id(proofB), id(proofT)
	g := newCommitGraph()
	root := id(evidenceTip)
	g.commit(root, nil)
	g.commit(p, []string{root})
	g.commit(a, []string{root})
	g.commit(b, []string{a})
	g.commit(tip, []string{b})
	g.commit(v, []string{p, b})
	pr := forge.PullRequest{HeadSHA: v, HeadRef: f.head, HeadRepoFullName: f.run.Repo, BaseRef: evidenceBase}
	wave := f.wave()
	wave["base_sha"], wave["integration_commit_shas"] = root, []string{p}
	g.mu.Lock()
	defer g.mu.Unlock()
	return &vouchProofGraph{
		vouchEvidenceFixture: f, prior: p, vouched: v, first: pr, last: pr, trustedRef: evidenceBase,
		object: v, tree: id(evidenceFold), parents: g.commits[v].parents,
		firstTip: tip, lastTip: tip, witness: wave,
		behind: proofCompareReply{ids: g.onlyInLocked(p, v)},
		ahead:  proofCompareReply{ids: g.onlyInLocked(v, p)},
		base:   proofCompareReply{ids: g.onlyInLocked(tip, p)},
	}
}

func (g *vouchProofGraph) seedProof(t *testing.T) {
	t.Helper()
	if g.earlier != nil {
		g.audit.seed(t, g.run.ID, CategoryOperatorCommitVouched, audit.ActorUser, g.earlier)
	}
	if g.witness != nil {
		g.seed(t, lineageIntegrationLedgerCategory, g.witness)
	}
}

func (g *vouchProofGraph) client() *githubclient.Client {
	tokens := &fakeTokenProvider{tok: "test"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.calls = append(g.calls, fmt.Sprintf("%d %s", tokens.lastInst(), r.URL.Path))
		if g.onRequest != nil && g.onRequest(w, r, len(g.calls)) {
			return
		}
		objects := func(ids []string) []map[string]string {
			out := make([]map[string]string, len(ids))
			for i, id := range ids {
				out[i] = map[string]string{"sha": id}
			}
			return out
		}
		path := r.PathValue("rest")
		switch {
		case strings.HasPrefix(path, "pulls/"):
			g.prReads++
			pr := g.first
			if g.prReads > 1 {
				pr = g.last
			}
			graphJSON(w, 200, map[string]any{
				"node_id": "PR_5943", "state": "open",
				"head": map[string]any{"sha": pr.HeadSHA, "ref": pr.HeadRef, "repo": map[string]string{"full_name": pr.HeadRepoFullName}},
				"base": map[string]string{"ref": pr.BaseRef},
			})
		case strings.HasPrefix(path, "git/commits/"):
			if g.commitStatus != 0 {
				w.WriteHeader(g.commitStatus)
				return
			}
			graphJSON(w, 200, map[string]any{"sha": g.object, "tree": map[string]string{"sha": g.tree}, "parents": objects(g.parents)})
		case strings.HasPrefix(path, "git/ref/heads/"):
			g.refReads++
			tip, status := g.firstTip, g.refStatus
			if g.refReads > 1 {
				tip, status = g.lastTip, g.rereadStatus
			}
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			graphJSON(w, 200, map[string]any{"object": map[string]string{"sha": tip}})
		case strings.HasPrefix(path, "compare/"):
			// A wrong operand still gets a working response. Only the exact
			// request trace can prove which immutable pair was compared.
			reply := g.base
			switch strings.TrimPrefix(path, "compare/") {
			case compareKey(g.vouched, g.prior):
				reply = g.behind
			case compareKey(g.prior, g.vouched):
				reply = g.ahead
			case compareKey(g.prior, g.lastTip):
				if g.lastTip != g.firstTip {
					// The moved tip would still contain B.
					reply.ids = append(slices.Clone(g.base.ids), g.lastTip)
				}
			}
			switch {
			case reply.status != 0:
				w.WriteHeader(reply.status)
			case reply.raw != "":
				_, _ = w.Write([]byte(reply.raw))
			default:
				graphJSON(w, 200, map[string]any{"commits": objects(reply.ids)})
			}
		default:
			graphNotFound(w)
		}
	})
	return &githubclient.Client{BaseURL: stub.GitHubBaseURL, Tokens: tokens, HTTP: &http.Client{Transport: stub.Transport(mux)}}
}

const (
	proofAheadRead  = 3
	proofCommitRead = 4
	proofTipRead    = 5
	proofBaseRead   = 6
	proofReread     = 7
)

func (g *vouchProofGraph) checkCalls(t *testing.T, count int) {
	t.Helper()
	const prefix = "42 /repos/example/widget/"
	ref := prefix + "git/ref/heads/" + g.trustedRef
	want := []string{
		prefix + "pulls/5943",
		prefix + "compare/" + compareKey(g.vouched, g.prior),
		prefix + "compare/" + compareKey(g.prior, g.vouched),
		prefix + "git/commits/" + g.vouched,
		ref, prefix + "compare/" + compareKey(g.prior, g.firstTip), ref,
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.Equal(g.calls, want[:count]) {
		t.Errorf("requests = %v, want %v", g.calls, want[:count])
	}
}

// Install these only after reading closure. The evidence resolver must
// inherit the same probe context on the child probe and every category.
type proofRunReads struct {
	*vouchEvidenceRuns
	before func(context.Context, string) error
}

func (p proofRunReads) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	if err := p.before(ctx, "children"); err != nil {
		return nil, err
	}
	return p.vouchEvidenceRuns.ListRuns(ctx, f)
}

type proofAuditReads struct {
	*vouchEvidenceAudit
	before func(context.Context, string) error
}

func (p proofAuditReads) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	if err := p.before(ctx, category); err != nil {
		return nil, err
	}
	return p.vouchEvidenceAudit.ListForRunByCategory(ctx, id, category)
}

// Exercise the caller-owned first observation and both directions on the
// wire. Stop before the caller-owned final PR read. No handler, append or
// publisher is involved in this proof.
func (g *vouchProofGraph) prove(t *testing.T, ctx context.Context) vouchBaseProof {
	t.Helper()
	g.seedProof(t)
	s := &Server{cfg: Config{RunRepo: g.runs, AuditRepo: g.audit, GitHub: g.client()}}
	gh := s.cfg.GitHub
	scope := forge.FromGitHubInstallationID(*g.run.InstallationID)
	repo, err := parseRepoOwnerName(g.run.Repo)
	if err != nil {
		t.Fatal(err)
	}
	first, err := gh.GetPullRequest(ctx, scope, repo, g.number)
	if err != nil || first.HeadSHA != g.vouched {
		t.Fatalf("initial PR = %+v, err %v", first, err)
	}
	behind, err := gh.CompareCommits(ctx, scope, repo, g.vouched, g.prior)
	if err != nil || len(behind) != 0 {
		t.Fatalf("reverse = %v, err %v", behind, err)
	}
	ids, err := gh.CompareCommits(ctx, scope, repo, g.prior, g.vouched)
	ahead, decision := vouchProofRange(g.prior, g.vouched, ids, err)
	if decision != vouchRangeValid {
		if ahead.index != nil || ahead.commits != nil {
			t.Error("refused range was usable")
		}
		return vouchBaseProof{Decision: decision}
	}
	if ahead.prior != g.prior || ahead.tip != g.vouched || !slices.Equal(ahead.commits, g.ahead.ids) {
		t.Fatalf("changed validated range: %+v", ahead)
	}
	ledger, complete := s.vouchClosureLedger(ctx, g.run)
	if !complete {
		t.Fatal("closure read failed")
	}
	before := maps.Clone(ledger)
	reads := len(g.audit.reads)
	if g.onEvidence != nil {
		s.cfg.RunRepo = proofRunReads{g.runs, g.onEvidence}
		s.cfg.AuditRepo = proofAuditReads{g.audit, g.onEvidence}
	}
	target := vouchProofTarget{Scope: scope, Repo: repo, Number: g.number}
	got := s.proveVouchBaseMerge(ctx, g.run, target, *first, ahead, ledger)
	if !maps.Equal(ledger, before) || len(g.audit.appended) != 0 {
		t.Error("proof changed closure or appended audit")
	}
	switch got.Decision {
	case vouchCommitFailed, vouchWrongCommit, vouchWrongParents, vouchWrongFirst, vouchWrongSecond:
		if len(g.audit.reads) != reads {
			t.Error("topology refusal read evidence")
		}
	}
	return got
}

type vouchRangeCase struct {
	name   string
	want   vouchProofDecision
	change func(*proofCompareReply)
}

func vouchRangeCases() []vouchRangeCase {
	add := func(ids ...string) func(*proofCompareReply) {
		return func(r *proofCompareReply) { r.ids = append(slices.Clone(ids), r.ids...) }
	}
	count := func(n int) func(*proofCompareReply) {
		return func(r *proofCompareReply) {
			extra := make([]string, n-len(r.ids))
			for i := range extra {
				extra[i] = fmt.Sprintf("%040x", i+1)
			}
			r.ids = append(extra, r.ids...)
		}
	}
	return []vouchRangeCase{
		{"read-error", vouchCompareFailed, func(r *proofCompareReply) { r.status = 500 }},
		{"malformed-json", vouchCompareFailed, func(r *proofCompareReply) { r.raw = `{"commits":` }},
		{"absent-list", vouchRangeEmpty, func(r *proofCompareReply) { r.raw = `{}` }},
		{"null-list", vouchRangeEmpty, func(r *proofCompareReply) { r.raw = `{"commits":null}` }},
		{"empty-list", vouchRangeEmpty, func(r *proofCompareReply) { r.raw = `{"commits":[]}` }},
		{"below-cap", vouchBaseProven, count(249)},
		{"at-cap", vouchRangeCapped, count(250)},
		{"over-cap", vouchRangeCapped, count(251)},
		{"blank-before-foreign", vouchRangeInvalid, add("", proofX)},
		{"short-id", vouchRangeInvalid, add(proofA[:8])},
		{"nonhex-id", vouchRangeInvalid, add(strings.Repeat("z", 40))},
		{"mixed-width", vouchRangeInvalid, add(strings.Repeat("c", 64))},
		{"duplicate-case", vouchRangeDuplicate, add(strings.ToUpper(proofB))},
		{"includes-prior", vouchRangeHasPrior, add(strings.ToUpper(evidenceMerge))},
		{"missing-tip", vouchRangeMissingTip, func(r *proofCompareReply) { r.ids = r.ids[:len(r.ids)-1] }},
	}
}

func TestVouchProofRange(t *testing.T) {
	for _, side := range []string{"ahead", "base"} {
		t.Run(side, func(t *testing.T) {
			for _, tc := range vouchRangeCases() {
				t.Run(tc.name, func(t *testing.T) {
					g := newVouchProofGraph(40)
					reply, stop := &g.ahead, proofAheadRead
					if side == "base" {
						reply, stop = &g.base, proofBaseRead
					}
					tc.change(reply)
					if tc.want == vouchBaseProven {
						// Both positive lists can contain 249 IDs. The extras
						// need a matching base when testing the ahead list.
						if side == "ahead" {
							tc.change(&g.base)
						}
						stop = proofReread
					}
					got := g.prove(t, t.Context())
					g.checkCalls(t, stop)
					if got.Decision != tc.want {
						t.Errorf("decision = %s, want %s", got.Decision, tc.want)
					}
					if side == "base" {
						count := len(reply.ids)
						if reply.raw != "" || reply.status != 0 {
							count = 0
						}
						if got.BaseCount != count || got.FirstGap != proofA || got.GapCount != 2 {
							t.Errorf("base range observations = %+v, want count %d and gaps A,B", got, count)
						}
					}
				})
			}
			t.Run("good-data-with-error", func(t *testing.T) {
				tip := proofV
				if side == "base" {
					tip = proofT
				}
				got, d := vouchProofRange(evidenceMerge, tip, []string{proofA, proofB, tip}, errors.New("partial"))
				if d != vouchCompareFailed || got.index != nil {
					t.Errorf("range with error = %s, want compare_failed without index", d)
				}
			})
		})
	}
}

type vouchGraphCase struct {
	name   string
	want   vouchProofDecision
	stop   int
	change func(*vouchProofGraph)
}

func (g *vouchProofGraph) earlierVouch(id string, verified bool) {
	p := map[string]any{"run_id": g.run.ID.String(), "vouched_sha": id, "reason": "prior edit"}
	if verified {
		p["prior_head_sha"], p["head_advance_verified"] = evidenceTip, true
	}
	g.earlier = p
}

func vouchGraphCases() []vouchGraphCase {
	parents := func(ids ...string) func(*vouchProofGraph) {
		return func(g *vouchProofGraph) { g.parents = ids }
	}
	foreign := func(g *vouchProofGraph) { g.ahead.ids = []string{proofA, proofX, proofB, proofV} }
	offBase := func(g *vouchProofGraph) { g.base.ids = []string{proofA, proofT} }
	retarget := func(g *vouchProofGraph) { g.first.BaseRef = "attacker" }
	tip := func(id string) func(*vouchProofGraph) {
		return func(g *vouchProofGraph) {
			g.firstTip, g.lastTip = id, id
			g.base.ids = []string{proofA, proofB, id}
		}
	}
	return []vouchGraphCase{
		{"tip", vouchBaseProven, proofReread, func(g *vouchProofGraph) {
			g.firstTip, g.lastTip = proofB, proofB
			g.base.ids = []string{proofA, proofB}
		}},
		{"older-on-diverged-base", vouchBaseProven, proofReread, func(*vouchProofGraph) {}},
		{"mixed-ledger", vouchBaseProven, proofReread, func(g *vouchProofGraph) {
			foreign(g)
			g.ahead.ids[1] = strings.ToUpper(proofX)
			g.earlierVouch(proofX, true)
		}},
		{"release-slash", vouchBaseProven, proofReread, func(g *vouchProofGraph) {
			g.trustedRef = "release/stable/v2"
			g.witness["base_ref"], g.first.BaseRef, g.last.BaseRef = g.trustedRef, g.trustedRef, g.trustedRef
		}},
		{"uppercase", vouchBaseProven, proofReread, func(g *vouchProofGraph) {
			g.prior = strings.ToUpper(g.prior)
			g.witness["integration_commit_shas"] = []string{g.prior}
			g.object = strings.ToUpper(g.object)
			g.parents[1] = strings.ToUpper(proofB)
			g.ahead.ids[2] = strings.ToUpper(proofV)
			g.ahead.ids[0] = strings.ToUpper(proofA)
			g.firstTip = strings.ToUpper(proofT)
		}},
		{"sha256", vouchBaseProven, proofReread, func(*vouchProofGraph) {}},
		{"commit-read-error", vouchCommitFailed, proofCommitRead, func(g *vouchProofGraph) { g.commitStatus = 500 }},
		{"absent-commit", vouchCommitFailed, proofCommitRead, func(g *vouchProofGraph) { g.commitStatus = 404 }},
		{"missing-tree", vouchCommitFailed, proofCommitRead, func(g *vouchProofGraph) { g.tree = "" }},
		{"wrong-object", vouchWrongCommit, proofCommitRead, func(g *vouchProofGraph) { g.object = proofX }},
		{"missing-object-id", vouchWrongCommit, proofCommitRead, func(g *vouchProofGraph) { g.object = "" }},
		{"no-parents", vouchWrongParents, proofCommitRead, parents()},
		{"single-parent", vouchWrongParents, proofCommitRead, parents(evidenceMerge)},
		{"extra-parent", vouchWrongParents, proofCommitRead, parents(evidenceMerge, proofB, proofX)},
		{"wrong-first", vouchWrongFirst, proofCommitRead, parents(proofX, proofB)},
		{"reversed", vouchWrongFirst, proofCommitRead, parents(proofB, evidenceMerge)},
		{"missing-first-id", vouchWrongFirst, proofCommitRead, parents("", proofB)},
		{"missing-parent-id", vouchWrongSecond, proofCommitRead, parents(evidenceMerge, "")},
		{"prefix-second", vouchWrongSecond, proofCommitRead, parents(evidenceMerge, proofB[:8])},
		{"second-is-tip", vouchWrongSecond, proofCommitRead, func(g *vouchProofGraph) {
			g.parents[1] = strings.ToUpper(proofV)
			g.base.ids = []string{proofA, proofB, proofV, proofT}
		}},
		{"absent-second-in-ahead", vouchWrongSecond, proofCommitRead, func(g *vouchProofGraph) { g.ahead.ids = []string{proofA, proofV} }},
		{"second-off-base", vouchParentOffBase, proofBaseRead, func(g *vouchProofGraph) { g.earlierVouch(proofB, true); offBase(g) }},
		{"foreign-parent", vouchParentOffBase, proofBaseRead, offBase},
		{"foreign-after-base", vouchForeignGap, proofBaseRead, foreign},
		{"unverified-foreign", vouchForeignGap, proofBaseRead, func(g *vouchProofGraph) { foreign(g); g.earlierVouch(proofX, false) }},
		{"several-gaps", vouchForeignGap, proofBaseRead, func(g *vouchProofGraph) { g.ahead.ids = []string{proofA, proofX, evidenceFold, proofB, proofV} }},
		{"evidence-refused", vouchEvidenceRefused, proofCommitRead, func(g *vouchProofGraph) { g.witness = nil }},
		{"evidence-width", vouchEvidenceWidth, proofCommitRead, func(g *vouchProofGraph) {
			g.witness["base_sha"], g.witness["integration_commit_shas"] = strings.Repeat("a", 64), []string{}
		}},
		{"wrong-request-number", vouchEvidenceRefused, proofCommitRead, func(g *vouchProofGraph) {
			*g.run.PullRequestURL = "https://github.com/example/widget/pull/7"
		}},
		{"misleading-query", vouchEvidenceRefused, proofCommitRead, func(g *vouchProofGraph) {
			*g.run.PullRequestURL = "https://github.com/example/widget/pull/7?next=/pull/5943"
		}},
		{"misleading-fragment", vouchEvidenceRefused, proofCommitRead, func(g *vouchProofGraph) {
			*g.run.PullRequestURL = "https://github.com/example/widget/pull/7#/pull/5943"
		}},
		{"pre-retarget-parent", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { retarget(g); g.last = g.first }},
		{"first-only-retarget", vouchPRMismatch, proofCommitRead, retarget},
		{"first-head-ref", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRef = "other" }},
		{"first-fork", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRepoFullName = "fork/widget" }},
		{"first-unknown-repo", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRepoFullName = "" }},
		{"first-empty-head-ref", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRef = "" }},
		{"first-empty-base", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.BaseRef = "" }},
		{"first-case-head", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRef = strings.ToUpper(g.head) }},
		{"first-case-repo", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.HeadRepoFullName = strings.ToUpper(g.run.Repo) }},
		{"first-case-target", vouchPRMismatch, proofCommitRead, func(g *vouchProofGraph) { g.first.BaseRef = strings.ToUpper(evidenceBase) }},
		{"ref-404", vouchTipAbsent, proofTipRead, func(g *vouchProofGraph) { g.refStatus = 404 }},
		{"ref-error", vouchTipFailed, proofTipRead, func(g *vouchProofGraph) { g.refStatus = 500 }},
		{"missing-tip-id", vouchTipFailed, proofTipRead, tip("")},
		{"short-tip", vouchTipInvalid, proofTipRead, tip(proofT[:8])},
		{"wrong-width-tip", vouchTipInvalid, proofTipRead, tip(strings.Repeat("d", 64))},
		{"bad-tip", vouchTipInvalid, proofTipRead, tip(strings.Repeat("z", 40))},
		{"base-compare-error", vouchCompareFailed, proofBaseRead, func(g *vouchProofGraph) { g.base.status = 500 }},
		{"tip-reread-error", vouchTipFailed, proofReread, func(g *vouchProofGraph) { g.rereadStatus = 500 }},
		{"tip-disappeared", vouchTipAbsent, proofReread, func(g *vouchProofGraph) { g.rereadStatus = 404 }},
		{"bad-reread", vouchTipInvalid, proofReread, func(g *vouchProofGraph) { g.lastTip = "bad" }},
		{"tip-changed", vouchTipMoved, proofReread, func(g *vouchProofGraph) { g.lastTip = proofX }},
	}
}

func (tc vouchGraphCase) graph() *vouchProofGraph {
	width := 40
	if tc.name == "sha256" {
		width = 64
	}
	g := newVouchProofGraph(width)
	tc.change(g)
	return g
}

func TestProveVouchBaseMerge(t *testing.T) {
	for _, tc := range vouchGraphCases() {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.graph()
			got := g.prove(t, t.Context())
			g.checkCalls(t, tc.stop)
			if got.Decision != tc.want {
				t.Errorf("decision = %s, want %s", got.Decision, tc.want)
			}
			gaps, remaining := 2, ""
			switch tc.name {
			case "absent-second-in-ahead", "second-off-base":
				gaps = 1
			case "foreign-parent":
				remaining = proofB
			case "foreign-after-base", "unverified-foreign":
				gaps, remaining = 3, proofX
			case "several-gaps":
				gaps, remaining = 4, proofX
			}
			if got.GapCount != gaps || got.FirstGap != g.ahead.ids[0] || got.Remaining != remaining {
				t.Errorf("gaps = %d first %q remaining %q, want %d first %q remaining %q", got.GapCount, got.FirstGap, got.Remaining, gaps, g.ahead.ids[0], remaining)
			}
			if tc.want != vouchCommitFailed && !slices.Equal(got.Parents, g.parents) {
				t.Errorf("parents = %v, want %v", got.Parents, g.parents)
			}
			if tc.want == vouchEvidenceRefused {
				refusal := vouchInvalidPR
				if tc.name == "evidence-refused" {
					refusal = vouchMissingBase
				}
				if got.Evidence.Refusal != refusal {
					t.Errorf("evidence refusal = %q, want %q", got.Evidence.Refusal, refusal)
				}
			}
			if tc.stop >= proofTipRead || tc.want == vouchPRMismatch {
				ev := got.Evidence
				if ev.BaseRef != g.trustedRef || ev.HeadRef != g.head || ev.Source != lineageIntegrationLedgerCategory || len(ev.Sequences) != 1 {
					t.Errorf("lost independent evidence: %+v", ev)
				}
			}
			var first, last string
			count := 0
			if tc.stop >= proofTipRead && g.refStatus == 0 {
				first = g.firstTip
			}
			if tc.stop >= proofBaseRead && g.base.status == 0 {
				count = len(g.base.ids)
			}
			if tc.stop == proofReread && g.rereadStatus == 0 {
				last = g.lastTip
			}
			if got.FirstTip != first || got.LastTip != last || got.BaseCount != count {
				t.Errorf("base observations = (%q,%d,%q), want (%q,%d,%q)", got.FirstTip, got.BaseCount, got.LastTip, first, count, last)
			}
		})
	}
	t.Run("wrong-request-repo", func(t *testing.T) {
		g := newVouchProofGraph(40)
		g.seedProof(t)
		s := &Server{cfg: Config{RunRepo: g.runs, AuditRepo: g.audit, GitHub: g.client()}}
		target := vouchProofTarget{Scope: forge.FromGitHubInstallationID(42), Repo: forge.RepoRef{Owner: "fork", Name: "widget"}, Number: 5943}
		ahead := vouchRange{prior: g.prior, tip: g.vouched, commits: g.ahead.ids, index: map[string]bool{proofA: true, proofB: true, proofV: true}}
		got := s.proveVouchBaseMerge(t.Context(), g.run, target, g.first, ahead, nil)
		g.checkCalls(t, 0)
		if got.Decision != vouchPRMismatch {
			t.Errorf("decision = %s, want pr_mismatch", got.Decision)
		}
	})
	// The concrete client cannot return a usable result alongside an
	// error, or a SHA with found=false. Exercise those boundaries directly.
	for _, tc := range []struct {
		name   string
		commit *forge.GitCommit
		err    error
	}{
		{"nil-commit", nil, nil},
		{"commit-with-error", &forge.GitCommit{SHA: proofV, TreeSHA: evidenceFold, Parents: []string{evidenceMerge, proofB}}, errors.New("partial")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ahead := vouchRange{prior: evidenceMerge, tip: proofV, index: map[string]bool{proofB: true}}
			var p vouchBaseProof
			if d := p.checkCommit(ahead, tc.commit, tc.err); d != vouchCommitFailed {
				t.Errorf("commit decision = %q, want commit_read_failed", d)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		found bool
		err   error
		want  vouchProofDecision
	}{
		{"ref-unfound", false, nil, vouchTipAbsent},
		{"tip-reread-unfound", false, nil, vouchTipAbsent},
		{"ref-with-error", true, errors.New("partial"), vouchTipFailed},
		{"reread-with-error", true, errors.New("partial"), vouchTipFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if d := vouchTipDecision(40, proofT, tc.found, tc.err); d != tc.want {
				t.Errorf("tip decision = %q, want %s", d, tc.want)
			}
		})
	}
	t.Run("proof-expiry", func(t *testing.T) {
		block := func(t *testing.T, ctx context.Context) {
			t.Helper()
			select {
			case <-ctx.Done():
			case <-time.After(timescale.D(2 * time.Second)):
				t.Fatal("read lost probe cancellation")
			}
		}
		for _, read := range []string{"children", lineageIntegrationLedgerCategory, lineageIntegrationCommitCategory, "pull_request_opened", "consolidated_pr_opened", CategoryBranchRebased} {
			t.Run(read, func(t *testing.T) {
				g := newVouchProofGraph(40)
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(100*time.Millisecond))
				defer cancel()
				want, _ := ctx.Deadline()
				g.onEvidence = func(observed context.Context, step string) error {
					if d, ok := observed.Deadline(); !ok || d != want {
						t.Errorf("evidence %s deadline = %v, want %v", step, d, want)
					}
					if step == read {
						block(t, observed)
					}
					return observed.Err()
				}
				got := g.prove(t, ctx)
				g.checkCalls(t, proofCommitRead)
				refusal := vouchEvidenceRead
				if read == "children" {
					refusal = vouchNotParent
				}
				if got.Decision != vouchEvidenceRefused || got.Evidence.Refusal != refusal || ctx.Err() != context.DeadlineExceeded || t.Context().Err() != nil {
					t.Errorf("expired evidence decision = %s/%s, want evidence_refused/%s with only child expired", got.Decision, got.Evidence.Refusal, refusal)
				}
			})
		}
		for _, tc := range []struct {
			name string
			stop int
			want vouchProofDecision
		}{
			{"commit", proofCommitRead, vouchCommitFailed},
			{"ref", proofTipRead, vouchTipFailed},
			{"compare", proofBaseRead, vouchCompareFailed},
			{"reread", proofReread, vouchProofCancelled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := newVouchProofGraph(40)
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(100*time.Millisecond))
				defer cancel()
				want, _ := ctx.Deadline()
				g.onRequest = func(w http.ResponseWriter, r *http.Request, n int) bool {
					if d, ok := r.Context().Deadline(); !ok || d != want {
						t.Errorf("request %d deadline = %v, want %v", n, d, want)
					}
					if n != tc.stop {
						return false
					}
					block(t, r.Context())
					// Return good final data even after expiry.
					if n == proofReread {
						return false
					}
					w.WriteHeader(http.StatusGatewayTimeout)
					return true
				}
				got := g.prove(t, ctx)
				g.checkCalls(t, tc.stop)
				if got.Decision != tc.want || ctx.Err() != context.DeadlineExceeded || t.Context().Err() != nil {
					t.Errorf("expired decision = %s, want %s with only child expired", got.Decision, tc.want)
				}
			})
		}
	})
}
