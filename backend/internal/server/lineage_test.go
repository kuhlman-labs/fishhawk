package server

import (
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

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/invariantmonitor"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// lineageGitHub is an in-test GitHub stub for the branch-lineage guard:
// it serves GET /pulls/{n} (the PR base ref) and GET /compare/{base...head}
// (the branch's commits) and records every compare call (base + head), so
// assertions can prove the anchor is the PR base ref — never the
// runner-reported base_sha.
//
// The #1932 fix-up re-review backstop (maybeBackstopFixupReReview →
// ComparePatch, dispatched on a detached s.bgReviews goroutine from
// succeedFixupPushStage's SUCCESS path) is a SECOND, background caller of the
// compare endpoint on fixup_pushed reports. Its ComparePatch fires strictly
// AFTER the synchronous lineage guard's compare, using the fixup report's
// base_sha as the compare base — so it can land mid-assertion and pollute a
// last-writer-wins slot. Every read of the stub's recorded state MUST
// therefore go through the guarded accessors below (compareCalls / lastBase /
// called): a bare field read racing the backstop goroutine's mutex-guarded
// write is still a data race under -race even though the writer locks (Go
// memory model — both sides must synchronize). Tests that exercise the
// success path drain the backstop with s.waitBackgroundReviews() before
// asserting.
type lineageGitHub struct {
	baseRef       string              // base.ref returned by GET /pulls/{n}
	headSHA       string              // head.sha returned by GET /pulls/{n}; "" => "H"
	commitsByBase map[string][]string // compare base -> commit SHAs returned
	prStatus      int                 // 0 => 200; non-2xx exercises GetPullRequest errors
	compareStatus int                 // 0 => 200; non-2xx exercises the fail-open path

	mu              sync.Mutex
	lastCompareBase string
	compares        []lineageCompareCall // every GET /compare call, in order
	compareCalled   bool
	prCalled        bool
}

// lineageCompareCall records one GET /compare invocation's base and head refs.
type lineageCompareCall struct {
	base string
	head string
}

// compareCalls returns a snapshot copy of every recorded GET /compare call, in
// call order. Guarded read — see the lineageGitHub doc on the #1932 backstop.
func (g *lineageGitHub) compareCalls() []lineageCompareCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]lineageCompareCall(nil), g.compares...)
}

// lastBase returns the base ref of the most recent GET /compare call. Guarded
// read — see the lineageGitHub doc on the #1932 backstop.
func (g *lineageGitHub) lastBase() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastCompareBase
}

// called reports whether the compare and PR endpoints were each hit. Guarded
// read — see the lineageGitHub doc on the #1932 backstop.
func (g *lineageGitHub) called() (compareCalled, prCalled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.compareCalled, g.prCalled
}

func newLineageGitHubClient(t *testing.T, stub *lineageGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, _ *http.Request) {
			stub.mu.Lock()
			stub.prCalled = true
			head := stub.headSHA
			stub.mu.Unlock()
			if stub.prStatus != 0 && stub.prStatus != http.StatusOK {
				w.WriteHeader(stub.prStatus)
				return
			}
			if head == "" {
				head = "H"
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","head":{"sha":%q},"base":{"ref":%q}}`, head, stub.baseRef)
		})
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead...}",
		func(w http.ResponseWriter, r *http.Request) {
			basehead := r.PathValue("basehead")
			base, head := basehead, ""
			if i := strings.Index(basehead, "..."); i >= 0 {
				base = basehead[:i]
				head = basehead[i+3:]
			}
			stub.mu.Lock()
			stub.compareCalled = true
			stub.lastCompareBase = base
			stub.compares = append(stub.compares, lineageCompareCall{base: base, head: head})
			stub.mu.Unlock()
			if stub.compareStatus != 0 && stub.compareStatus != http.StatusOK {
				w.WriteHeader(stub.compareStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var sb strings.Builder
			sb.WriteString(`{"commits":[`)
			for i, sha := range stub.commitsByBase[base] {
				if i > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, `{"sha":%q}`, sha)
			}
			sb.WriteString(`]}`)
			_, _ = w.Write([]byte(sb.String()))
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

// newReverifyGitHubClient builds the lineage GitHub stub with the live PR
// head SHA set, so GetPullRequest returns it for ReverifyBranchLineage's
// compare anchor.
func newReverifyGitHubClient(t *testing.T, stub *lineageGitHub, headSHA string) *githubclient.Client {
	t.Helper()
	stub.headSHA = headSHA
	return newLineageGitHubClient(t, stub)
}

// newLineageServer wires a PR-upload server with GitHub stubbed for the
// lineage guard, seeding the given run + stage.
func newLineageServer(t *testing.T, gh *githubclient.Client, runRow *run.Run, stage *run.Stage) (*Server, *signingFake, *auditFake, *promptRunRepo) {
	t.Helper()
	sf := newSigningFake()
	ar := newFakeArtifactRepo()
	au := newAuditFake()
	rr := newPromptRunRepo()
	rr.getStages[stage.ID] = stage
	rr.getRuns[runRow.ID] = runRow
	s := New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  sf,
		ArtifactRepo: ar,
		AuditRepo:    au,
		RunRepo:      rr,
		GitHub:       gh,
	})
	return s, sf, au, rr
}

func instID(v int64) *int64 { return &v }

// seedRunHeadEntry adds a seeded head-report audit entry for latestRunHeadSHA
// tests.
func seedRunHeadEntry(au *auditFake, runID uuid.UUID, category, headSHA string, seq int64) {
	rid := runID
	payload, _ := json.Marshal(map[string]any{"head_sha": headSHA})
	au.seeded = append(au.seeded, &audit.Entry{
		RunID: &rid, Category: category, Sequence: seq, Payload: payload,
	})
}

// The ordinary target agrees with acceptance on shared reports. Only
// acceptance follows the wider ledger and recorded advances.
func TestLatestRunHeadSHA(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	s1 := ahHead(id, CategoryAcceptanceScenariosPushed, 1, 40, reportS1)
	f := ahHead(id, "fixup_pushed", 2, 30, reportF)
	s2 := ahHead(id, CategoryAcceptanceScenariosPushed, 3, 20, reportS2)
	late := ahHead(id, "pull_request_opened", 4, 10, ahX)
	for _, tc := range []struct {
		name                 string
		rows                 []*audit.Entry
		recorded, acceptance string
	}{
		{"S1", []*audit.Entry{s1}, reportS1, reportS1},
		{"F", []*audit.Entry{s1, f}, reportF, reportF},
		{"S2", []*audit.Entry{s1, f, s2}, reportS2, reportS2},
		{"late PR", []*audit.Entry{s1, f, s2, late}, ahX, ahX},
		{"conflict", []*audit.Entry{s1, f, ahHead(id, CategoryConflictResolutionPushed, 3, 20, ahC)}, reportF, ahC},
		{"integration", []*audit.Entry{s1, f, ahIntegration(id, 3, 20, ahF1)}, reportF, ahF1},
		{"clean rebase", []*audit.Entry{s1, f, ahClean(id, 3, 20, reportF, ahM)}, reportF, ahM},
		{"verified vouch", []*audit.Entry{s1, f, ahVerifiedVouch(id, 3, reportF, ahV)}, reportF, ahV},
	} {
		t.Run(tc.name, func(t *testing.T) {
			au := newAuditFake()
			au.seeded = tc.rows
			s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
			if got, ok, err := s.latestRunHeadSHA(ctx, id); err != nil || !ok || got != tc.recorded {
				t.Errorf("latestRunHeadSHA = (%q, %v, %v), want %q", got, ok, err, tc.recorded)
			}
			if got, err := s.acceptanceHeadAsOf(ctx, id, 0, false); err != nil || got != tc.acceptance {
				t.Errorf("acceptanceHeadAsOf = (%q, %v), want %q", got, err, tc.acceptance)
			}
		})
	}
	t.Run("later read error discards S1", func(t *testing.T) {
		au := newAuditFake()
		au.seeded = []*audit.Entry{s1}
		fault := errors.New("fix-up read failed")
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: &categoryErrAudit{auditFake: au, errFor: map[string]error{"fixup_pushed": fault}}})
		if got, ok, err := s.latestRunHeadSHA(ctx, id); !errors.Is(err, fault) || ok || got != "" {
			t.Errorf("latestRunHeadSHA = (%q, %v, %v), want only the read error", got, ok, err)
		}
	})
	t.Run("prefers newest fixup_pushed", func(t *testing.T) {
		runID := uuid.New()
		au := newAuditFake()
		seedRunHeadEntry(au, runID, "pull_request_opened", "prhead", 1)
		seedRunHeadEntry(au, runID, "fixup_pushed", "oldfix", 3)
		seedRunHeadEntry(au, runID, "fixup_pushed", "newfix", 7)
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		got, ok, err := s.latestRunHeadSHA(context.Background(), runID)
		if err != nil || !ok || got != "newfix" {
			t.Errorf("latestRunHeadSHA = (%q, %v, %v); want (newfix, true, nil)", got, ok, err)
		}
	})
	t.Run("falls back to PR-open head", func(t *testing.T) {
		runID := uuid.New()
		au := newAuditFake()
		seedRunHeadEntry(au, runID, "pull_request_opened", "prhead", 1)
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		got, ok, err := s.latestRunHeadSHA(context.Background(), runID)
		if err != nil || !ok || got != "prhead" {
			t.Errorf("latestRunHeadSHA = (%q, %v, %v); want (prhead, true, nil)", got, ok, err)
		}
	})
	t.Run("no head recorded", func(t *testing.T) {
		au := newAuditFake()
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		got, ok, err := s.latestRunHeadSHA(context.Background(), uuid.New())
		if err != nil || ok || got != "" {
			t.Errorf("latestRunHeadSHA = (%q, %v, %v); want (\"\", false, nil)", got, ok, err)
		}
	})
	t.Run("read error surfaces", func(t *testing.T) {
		au := newAuditFake()
		au.listByCategoryErr = errors.New("audit down")
		s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})
		if _, _, err := s.latestRunHeadSHA(context.Background(), uuid.New()); err == nil {
			t.Error("expected a read error to surface")
		}
	})
}

// foreignViolation finds the invariant_violation audit entry the guard
// emits for a foreign commit, if any.
func foreignViolation(au *auditFake) *audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	for i := range au.appended {
		p := au.appended[i]
		if p.Category != invariantmonitor.CategoryInvariantViolation {
			continue
		}
		var payload struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(p.Payload, &payload) == nil &&
			payload.Kind == invariantmonitor.KindForeignCommitOnBranch {
			return &au.appended[i]
		}
	}
	return nil
}

func transitionedTo(rr *promptRunRepo, to run.StageState) bool {
	for _, c := range rr.transitionStageCalls {
		if c.To == to {
			return true
		}
	}
	return false
}

// TestVerifyBranchLineage_CaseA_Contamination reproduces #797's shape: a
// foreign commit that is the PARENT of the reported head (an ancestor the
// runner-reported base would have hidden) rides the run branch. The guard
// must fail the implement stage category-B, emit a foreign_commit_on_branch
// invariant_violation naming the foreign SHA, and NOT open the review gate.
func TestVerifyBranchLineage_CaseA_Contamination(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // parent of head, not in ledger

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {foreign, head}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	body := mustPRBody(t, head)
	w := shipPRRequest(t, s, runID, stageID, priv, body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch invariant_violation audit entry, got none")
	}
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != foreign {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, foreign)
	}
	if !transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was not failed")
	}
	if transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("stage advanced to the review gate despite a lineage violation")
	}
	// The anchor must be the PR base ref ("main"), NOT the report's base_sha.
	// (A category-B PR-open failure does not reach maybeBackstopFixupReReview,
	// so there is no backstop compare to race here.)
	if b := stub.lastBase(); b != "main" {
		t.Errorf("compare base = %q, want %q (PR base ref, not report base_sha)", b, "main")
	}
}

// TestVerifyBranchLineage_CaseB_CleanPasses is the control: every branch
// commit is a ledger member, so the guard passes and the review gate opens
// with no violation.
func TestVerifyBranchLineage_CaseB_CleanPasses(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}}, // only the run's own commit
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustPRBody(t, head), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation on a clean branch: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("clean branch did not advance to the review gate")
	}
}

// TestVerifyBranchLineage_CaseB_FixupVariant exercises the fixup_pushed
// boundary with a two-member ledger (a prior pull_request_opened head plus
// the fix-up head). Both compare-returned SHAs are members, so it passes.
// The PR number is resolved from the run's pull_request_url (no body PR).
func TestVerifyBranchLineage_CaseB_FixupVariant(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const h1 = "1111111111111111111111111111111111111111" // original PR-open head
	const h2 = "2222222222222222222222222222222222222222" // fix-up head

	stub := &lineageGitHub{
		baseRef:       "main",
		headSHA:       h2, // the forge shows the fix-up head the report names (ADR-141)
		commitsByBase: map[string][]string{"main": {h1, h2}},
	}
	gh := newLineageGitHubClient(t, stub)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	// Seed the prior pull_request_opened ledger entry so h1 is a member.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, h1)),
	})
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustFixupBody(t, h2), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// A clean fixup_pushed report reaches succeedFixupPushStage's success path,
	// which dispatches the #1932 re-review backstop on a detached
	// s.bgReviews goroutine. Drain it BEFORE any stub read so the backstop's
	// own compare cannot land mid-assertion (the CI-flaking race, #1967): the
	// sync.WaitGroup.Wait return establishes a happens-before edge over the
	// goroutine's guarded stub writes.
	s.waitBackgroundReviews()
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation on a clean fix-up: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("clean fix-up did not advance the stage")
	}
	// The lineage guard runs synchronously (pullrequest.go verifyBranchLineage)
	// strictly BEFORE maybeBackstopFixupReReview is invoked, so the FIRST
	// recorded compare is deterministically the guard's own — anchored on the
	// PR base ref ("main"), never the report's base_sha. Scope the assertion to
	// that first call instead of a last-writer-wins slot the backstop pollutes.
	calls := stub.compareCalls()
	if len(calls) == 0 {
		t.Fatal("no compare call recorded; expected the lineage guard's compare")
	}
	if calls[0].base != "main" {
		t.Errorf("lineage compare base = %q, want %q", calls[0].base, "main")
	}
	// Positively pin the backstop provenance: it fires from the SUCCESS path
	// with the fixup report's coordinates — compare base = the report base_sha
	// ("2222...") and head = the fix-up head h2 — as a subsequent call, not a
	// rejected-report dispatch and not another test's leaked goroutine.
	var sawBackstop bool
	for _, c := range calls[1:] {
		if c.base == "2222222222222222222222222222222222222222" && c.head == h2 {
			sawBackstop = true
			break
		}
	}
	if !sawBackstop {
		t.Errorf("backstop compare (base=2222..., head=%q) not recorded among %+v", h2, calls)
	}
}

// TestVerifyBranchLineage_NonDefaultBase is the binding-condition guard: a
// run whose REAL base is a non-default branch, carrying commits that are
// legitimately on that base, must PASS. A hardcoded "main" anchor would
// false-flag the base-branch-only commits; resolving the PR's actual base
// ref ("release-1.0") excludes them.
func TestVerifyBranchLineage_NonDefaultBase(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"
	const baseOnly = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	stub := &lineageGitHub{
		baseRef: "release-1.0",
		commitsByBase: map[string][]string{
			// Against the REAL base, the merge-base excludes base-only commits.
			"release-1.0": {head},
			// A hardcoded "main" would wrongly surface the base-only commit.
			"main": {baseOnly, head},
		},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustPRBody(t, head), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("false-flagged a legit non-default-base run: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("legit non-default-base run did not advance to the review gate")
	}
	// A clean PR-open report does not reach the fixup re-review backstop, so
	// the last compare is the lineage guard's own. Read guarded regardless, so
	// a future background compare caller can't make this a latent race.
	if b := stub.lastBase(); b != "release-1.0" {
		t.Errorf("compare base = %q, want %q (the run's real base, not the default branch)",
			b, "release-1.0")
	}
}

// TestVerifyBranchLineage_ChildPush_Contamination exercises the guard's
// SECOND call site — succeedChildPushStage (Outcome="pushed"), the
// decomposed-child shared-branch boundary. A foreign commit on the shared
// branch must fail the child implement stage category-B, emit a
// foreign_commit_on_branch violation, and NOT advance the stage. The child
// push body carries no PR number, so the anchor resolves from the run's
// tracked pull_request_url.
func TestVerifyBranchLineage_ChildPush_Contamination(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // not in ledger

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {foreign, head}},
	}
	gh := newLineageGitHubClient(t, stub)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustChildPushBody(t, head), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch invariant_violation audit entry, got none")
	}
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != foreign {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, foreign)
	}
	if !transitionedTo(rr, run.StageStateFailed) {
		t.Error("child-push stage was not failed")
	}
	if transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("child-push stage advanced despite a lineage violation")
	}
	// A child-push (Outcome="pushed") does not reach maybeBackstopFixupReReview,
	// so there is no backstop compare to race; still read guarded for uniformity.
	if b := stub.lastBase(); b != "main" {
		t.Errorf("compare base = %q, want %q (PR base ref)", b, "main")
	}
}

// TestVerifyBranchLineage_LedgerDegradesOnReadError exercises
// buildReportedHeadLedger's WARN-and-skip branch: when ListForRunByCategory
// returns an error for the ledger categories, the ledger degrades gracefully
// (falling back to the current report's head_sha bootstrap) and a clean run
// still PASSES rather than being blocked. A read error must never produce a
// false foreign-commit verdict.
func TestVerifyBranchLineage_LedgerDegradesOnReadError(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}}, // only the run's own commit
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	// Ledger category reads fail. Review and obligation reads stay healthy: a fault
	// there answers 500 and moves nothing (ADR-140 (#5047) D9), which
	// TestShipPullRequest_ReviewObligationMissing_Refused/list_read_error pins.
	s.cfg.AuditRepo = &categoryErrAudit{auditFake: au, errFor: lineageLedgerReadFault(errors.New("audit read boom"))}
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustPRBody(t, head), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("ledger read-error path emitted a violation: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("ledger degradation path did not advance the happy path")
	}
}

// guardReadsItsOwnTxRepo models the store's guarded edge, whose evidence read runs
// inside the edge's own transaction rather than through the handler's audit reads.
// fixup_pushed is both a lineage ledger row and a variant mode row, so a fault on the
// handler's ledger read must not reach the guard here. A fault on the guard's own
// read answers 500: TestShipPullRequest_VariantEdge_Modes/read_error_500 pins that.
type guardReadsItsOwnTxRepo struct {
	*promptRunRepo
	au *auditFake
}

func (r guardReadsItsOwnTxRepo) TransitionStageFromAttemptGuarded(ctx context.Context, id uuid.UUID, _, to run.StageState, _ string, completion *run.StageCompletion, guard run.StageEdgeGuard) (*run.Stage, error) {
	stage, err := r.GetStage(ctx, id)
	if err != nil {
		return nil, err
	}
	var rows []run.StageEdgeGuardRow
	for _, category := range guard.Categories {
		entries, lerr := r.au.ListForRunByCategory(ctx, stage.RunID, category)
		if lerr != nil {
			return nil, lerr
		}
		for _, entry := range entries {
			rows = append(rows, run.StageEdgeGuardRow{Category: category, Sequence: entry.Sequence, StageID: entry.StageID, Payload: entry.Payload})
		}
	}
	if derr := guard.Decide(rows); derr != nil {
		return nil, derr
	}
	return r.TransitionStage(ctx, id, to, completion)
}

// lineageLedgerReadFault fails every own-lineage head, vouch and integration ledger
// category, leaving every other read healthy.
func lineageLedgerReadFault(err error) map[string]error {
	errFor := map[string]error{lineageVouchLedgerCategory: err, "slices_integrated": err, "integration_commit_recorded": err}
	for _, category := range lineageLedgerCategories {
		errFor[category] = err
	}
	return errFor
}

// TestVerifyBranchLineage_MultiPushLedgerReadErrorFailsOpen is the regression
// for the partial-ledger false-block: on a MULTI-push run (compare returns the
// original PR-open head h1 PLUS the current head h2 — both legitimate), if the
// audit reads fail, an incomplete ledger would degrade to {h2} only and
// false-flag h1 as foreign, producing a false category-B failure of a clean
// run. The guard must instead FAIL OPEN when the ledger cannot be built
// completely (a contamination MISS is acceptable; a false BLOCK is not). With
// the fix the run advances with no violation; pre-fix it failed the stage and
// emitted a foreign_commit_on_branch violation against h1.
func TestVerifyBranchLineage_MultiPushLedgerReadErrorFailsOpen(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const h1 = "1111111111111111111111111111111111111111" // original PR-open head (legit)
	const h2 = "2222222222222222222222222222222222222222" // current fix-up head (legit)

	stub := &lineageGitHub{
		baseRef:       "main",
		headSHA:       h2,                                    // the forge shows the fix-up head the report names (ADR-141)
		commitsByBase: map[string][]string{"main": {h1, h2}}, // both legitimate run commits
	}
	gh := newLineageGitHubClient(t, stub)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	// h1's ledger entry exists, but every ledger category read fails — so it cannot
	// be loaded and the ledger is incomplete. Without fail-open, h1 is mis-flagged.
	// Review and obligation reads stay healthy: a fault there answers 500 and moves
	// nothing (ADR-140 (#5047) D9), which TestShipPullRequest_VariantEdge_Modes pins.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, h1)),
	}, &audit.Entry{
		RunID:    &runID,
		StageID:  &stageID,
		Category: "implement_review_started",
		Payload:  json.RawMessage(`{"head_sha":""}`),
	})
	s.cfg.AuditRepo = &categoryErrAudit{auditFake: au, errFor: lineageLedgerReadFault(errors.New("audit read boom"))}
	s.cfg.RunRepo = guardReadsItsOwnTxRepo{promptRunRepo: rr, au: au}
	priv, _ := sf.issue(t, runID)

	// Although this is a fixup_pushed report, the #1932 re-review backstop is
	// guarded OFF here: the seeded implement_review_started row has an empty head,
	// so guard (c) in maybeBackstopFixupReReview returns before spawning the
	// s.bgReviews goroutine — no background compare to race the stub reads below.
	// The compare-base check at the end of this test proves it stayed off.
	w := shipPRRequest(t, s, runID, stageID, priv, mustFixupBody(t, h2), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()
	for _, call := range stub.compareCalls() {
		if call.base != "main" {
			t.Errorf("compare from base %q: the re-review backstop must stay off, leaving only the lineage guard's compare", call.base)
		}
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("incomplete-ledger path false-flagged a legitimate prior head: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("incomplete-ledger fail-open did not advance the clean multi-push run")
	}
}

// TestVerifyBranchLineage_CaseC_FailOpenOnCompareError: a CompareCommits
// error (transient GitHub failure) must WARN and proceed — the happy path
// advances, no violation.
func TestVerifyBranchLineage_CaseC_FailOpenOnCompareError(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{
		baseRef:       "main",
		compareStatus: http.StatusInternalServerError,
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustPRBody(t, head), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("fail-open path emitted a violation: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("fail-open path did not advance the happy path")
	}
}

// TestVerifyBranchLineage_CaseC_FailOpenOnNilInstallation: a run with no
// installation ID has nothing to anchor on — the guard fails open before any
// GitHub call, the happy path advances, no violation.
func TestVerifyBranchLineage_CaseC_FailOpenOnNilInstallation(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const head = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{baseRef: "main", commitsByBase: map[string][]string{"main": {head}}}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: nil}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, rr := newLineageServer(t, gh, runRow, stage)
	priv, _ := sf.issue(t, runID)

	w := shipPRRequest(t, s, runID, stageID, priv, mustPRBody(t, head), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("nil-installation path emitted a violation: %+v", v)
	}
	if !transitionedTo(rr, run.StageStateAwaitingApproval) {
		t.Error("nil-installation path did not advance the happy path")
	}
	if compareCalled, prCalled := stub.called(); compareCalled || prCalled {
		t.Error("nil-installation path made a GitHub call; expected early fail-open")
	}
}

// notifyCount returns how many lineage_violation status notifies were
// recorded by counting status-comment refire attempts is not directly
// observable; instead we assert on the emitted invariant audit entries,
// which the shared writer emits in lockstep with the notify. A second
// helper counts the foreign_commit_on_branch audit rows.
func foreignViolationCount(au *auditFake) int {
	au.mu.Lock()
	defer au.mu.Unlock()
	n := 0
	for i := range au.appended {
		p := au.appended[i]
		if p.Category != invariantmonitor.CategoryInvariantViolation {
			continue
		}
		var payload struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(p.Payload, &payload) == nil &&
			payload.Kind == invariantmonitor.KindForeignCommitOnBranch {
			n++
		}
	}
	return n
}

// TestReverifyBranchLineage_EmptySeed_FlagsForeignTip proves the critical
// out-of-band subtlety: ReverifyBranchLineage seeds the ledger with "" so
// the live PR tip is NOT auto-whitelisted. A foreign current tip absent from
// any reported-head ledger entry is flagged (clean=false) with an emitted
// invariant audit — exactly the contamination #862's merge-resolution check
// must catch.
func TestReverifyBranchLineage_EmptySeed_FlagsForeignTip(t *testing.T) {
	runID := uuid.New()
	const head = "1111111111111111111111111111111111111111" // live PR tip, NOT in ledger

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}},
	}
	gh := newReverifyGitHubClient(t, stub, head)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})

	clean := s.ReverifyBranchLineage(context.Background(), runID, 42)
	if clean {
		t.Fatal("expected clean=false for a foreign live tip under empty seed")
	}
	if foreignViolationCount(au) != 1 {
		t.Fatalf("foreign_commit_on_branch audit count = %d, want 1", foreignViolationCount(au))
	}
	v := foreignViolation(au)
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
		StageID      string `json:"stage_id"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != head {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, head)
	}
	if payload.StageID != "" {
		t.Errorf("stage_id = %q, want empty (no producing stage at merge time)", payload.StageID)
	}
	// Detect-only: no stage was failed.
	if v.StageID != nil {
		t.Errorf("audit StageID = %v, want nil at merge resolution", v.StageID)
	}
}

// TestReverifyBranchLineage_CleanBranch: every commit is attributable (a
// reported-head ledger entry covers the tip), so ReverifyBranchLineage returns
// clean=true and emits no audit.
func TestReverifyBranchLineage_CleanBranch(t *testing.T) {
	runID := uuid.New()
	const head = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}},
	}
	gh := newReverifyGitHubClient(t, stub, head)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	// Seed the run's own PR-open head so the tip is a ledger member.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, head)),
	})

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true for an attributable branch")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation on a clean branch: %+v", v)
	}
}

// TestReverifyBranchLineage_FailOpen covers the fail-open paths: nil GitHub,
// empty base ref, and a CompareCommits error each return clean=true and emit
// no audit. A transient failure must never wrongly refuse a merged run.
func TestReverifyBranchLineage_FailOpen(t *testing.T) {
	runID := uuid.New()
	const head = "1111111111111111111111111111111111111111"
	prURL := "https://github.com/x/y/pull/42"

	t.Run("nil github", func(t *testing.T) {
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, _ := newLineageServer(t, nil, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("nil GitHub should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("nil GitHub emitted an audit")
		}
	})

	t.Run("empty base ref", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "", commitsByBase: map[string][]string{"main": {head}}}
		gh := newReverifyGitHubClient(t, stub, head)
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("empty base ref should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("empty base ref emitted an audit")
		}
	})

	t.Run("compare error", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "main", compareStatus: http.StatusInternalServerError}
		gh := newReverifyGitHubClient(t, stub, head)
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("compare error should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("compare error emitted an audit")
		}
	})

	t.Run("get run error", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "main", commitsByBase: map[string][]string{"main": {head}}}
		gh := newReverifyGitHubClient(t, stub, head)
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		rr.runErr = errors.New("load run boom")
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("get run error should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("get run error emitted an audit")
		}
	})

	t.Run("unparseable repo", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "main", commitsByBase: map[string][]string{"main": {head}}}
		gh := newReverifyGitHubClient(t, stub, head)
		runRow := &run.Run{ID: runID, Repo: "noslash", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("unparseable repo should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("unparseable repo emitted an audit")
		}
	})

	t.Run("get pull request error", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "main", prStatus: http.StatusInternalServerError,
			commitsByBase: map[string][]string{"main": {head}}}
		gh := newReverifyGitHubClient(t, stub, head)
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99), PullRequestURL: &prURL}
		s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
			t.Error("get pull request error should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("get pull request error emitted an audit")
		}
	})

	t.Run("no pr number and no pr url", func(t *testing.T) {
		stub := &lineageGitHub{baseRef: "main", commitsByBase: map[string][]string{"main": {head}}}
		gh := newReverifyGitHubClient(t, stub, head)
		// prNumber=0 and PullRequestURL nil => no anchor; fail open before
		// any GitHub call.
		runRow := &run.Run{ID: runID, Repo: "x/y", InstallationID: instID(99)}
		s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
		if clean := s.ReverifyBranchLineage(context.Background(), runID, 0); !clean {
			t.Error("missing pr number/url should fail open clean")
		}
		if foreignViolationCount(au) != 0 {
			t.Error("missing pr number/url emitted an audit")
		}
		if compareCalled, prCalled := stub.called(); prCalled || compareCalled {
			t.Error("missing pr number/url made a GitHub call; expected early fail-open")
		}
	})
}

// categoryErrAudit wraps auditFake to fail ListForRunByCategory for the
// named categories while leaving every other category readable (the embedded
// fake answers them). This lets a test fail JUST the merge-resolution dedup
// read of invariant_violation (#862) without also breaking the lineage-ledger
// category reads — the plain auditFake's listByCategoryErr fails all reads.
// AppendChained/seeded still flow through the embedded fake, so
// foreignViolationCount(au) observes the emit.
type categoryErrAudit struct {
	*auditFake
	errFor map[string]error
}

func (c *categoryErrAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if err := c.errFor[category]; err != nil {
		return nil, err
	}
	return c.auditFake.ListForRunByCategory(ctx, runID, category)
}

// TestReverifyBranchLineage_DedupReadErrorProceedsToEmit covers the
// foreignCommitAlreadyRecorded read-error fail-open: when the dedup read of
// the invariant_violation category fails, the guard cannot prove the
// contamination is already on record, so it proceeds with the emit (a
// duplicate emit is preferable to suppressing a genuine violation). The
// lineage-ledger reads still succeed (only the invariant_violation category
// read fails), so detection reaches the dedup check rather than failing open
// at the ledger. A matching prior entry is seeded that WOULD dedup if the
// read succeeded — proving the emit is driven by the read error, not absence.
func TestReverifyBranchLineage_DedupReadErrorProceedsToEmit(t *testing.T) {
	runID := uuid.New()
	const head = "1111111111111111111111111111111111111111" // foreign live tip, not in ledger

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}},
	}
	gh := newReverifyGitHubClient(t, stub, head)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	stage := &run.Stage{ID: uuid.New(), RunID: runID}
	s, _, au, _ := newLineageServer(t, gh, runRow, stage)
	// A matching prior violation that would dedup the emit IF the read
	// succeeded — so a non-emit here could only mean the read worked.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: invariantmonitor.CategoryInvariantViolation,
		Payload: json.RawMessage(fmt.Sprintf(
			`{"kind":%q,"offending_sha":%q,"head_sha":%q}`,
			invariantmonitor.KindForeignCommitOnBranch, head, head)),
	})
	// Fail ONLY the dedup read; leave the lineage-ledger categories readable
	// so detection completes and reaches foreignCommitAlreadyRecorded. The
	// wrapper delegates every other category to au, so AppendChained + seeded
	// still flow through au and foreignViolationCount(au) sees the emit.
	s.cfg.AuditRepo = &categoryErrAudit{
		auditFake: au,
		errFor: map[string]error{
			invariantmonitor.CategoryInvariantViolation: errors.New("dedup read boom"),
		},
	}

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("expected clean=false for a foreign tip")
	}
	if got := foreignViolationCount(au); got != 1 {
		t.Fatalf("dedup read-error path: audit count = %d, want 1 (proceed-with-emit)", got)
	}
}

// TestReverifyBranchLineage_Idempotent is the binding-condition test: two
// consecutive ReverifyBranchLineage calls on the SAME contaminated head emit
// the invariant audit + notify exactly ONCE (the merge reconciler re-polls
// the parked run every tick). The second call still returns clean=false but
// does not re-emit. A DIFFERENT offending SHA emits again.
func TestReverifyBranchLineage_Idempotent(t *testing.T) {
	runID := uuid.New()
	const head1 = "1111111111111111111111111111111111111111"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head1}},
	}
	gh := newReverifyGitHubClient(t, stub, head1)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("first call: expected clean=false")
	}
	if got := foreignViolationCount(au); got != 1 {
		t.Fatalf("after first call: audit count = %d, want 1", got)
	}
	// Second call on the same contamination: still clean=false, NO re-emit.
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("second call: expected clean=false (run stays parked/flagged)")
	}
	if got := foreignViolationCount(au); got != 1 {
		t.Fatalf("after second call: audit count = %d, want 1 (idempotent, no spam)", got)
	}

	// A genuinely different foreign commit must emit again.
	const head2 = "2222222222222222222222222222222222222222"
	stub.mu.Lock()
	stub.baseRef = "main"
	stub.commitsByBase = map[string][]string{"main": {head2}}
	stub.headSHA = head2
	stub.mu.Unlock()
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("different-SHA call: expected clean=false")
	}
	if got := foreignViolationCount(au); got != 2 {
		t.Fatalf("after different-SHA call: audit count = %d, want 2 (distinct contamination emits)", got)
	}
}

// seedDecompositionChild registers a decomposition child run (DecomposedFrom
// = parentID) in the run repo and seeds an audit entry of the given category
// (child_pushed / fixup_pushed) carrying headSHA on the CHILD's chain — the
// real placement (#1038 root cause): succeedChildPushStage appends with the
// reporting child's run ID, never the parent's.
func seedDecompositionChild(rr *promptRunRepo, au *auditFake, parentID uuid.UUID,
	category, headSHA string) uuid.UUID {
	childID := uuid.New()
	parent := parentID
	rr.getRuns[childID] = &run.Run{ID: childID, Repo: "x/y", DecomposedFrom: &parent}
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &childID,
		Category: category,
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, headSHA)),
	})
	return childID
}

// TestReverifyBranchLineage_DecompositionFanOutClean is the #1038 regression
// (the wedge/self-heal test): a decomposition parent whose shared branch
// carries three sibling child commits, each reported as child_pushed on the
// CHILD's own chain, while the parent's own chain holds only the
// consolidated-PR head (the branch tip). Pre-fix the parent-side
// merge-resolution re-check saw only the tip in the ledger and false-flagged
// the earlier siblings as foreign, parking the run forever. With the
// decomposition-aware ledger the fan-out re-verifies clean=true — exactly
// the verdict that lets the reconciler's resolve path terminalize the parked
// parent. A previously-recorded violation entry (the false positive already
// on the wedged run's chain) is seeded to prove a now-clean verdict is not
// suppressed by prior contamination history.
func TestReverifyBranchLineage_DecompositionFanOutClean(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111" // slice 1 child commit
	const c2 = "2222222222222222222222222222222222222222" // slice 2 child commit
	const c3 = "3333333333333333333333333333333333333333" // slice 3 child commit = branch tip

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, c2, c3}},
	}
	gh := newReverifyGitHubClient(t, stub, c3)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	// The parent's OWN chain carries only the consolidated-PR head (the tip).
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, c3)),
	})
	seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	seedDecompositionChild(rr, au, runID, "child_pushed", c2)
	seedDecompositionChild(rr, au, runID, "child_pushed", c3)
	// The false positive a pre-fix tick already recorded on the wedged run.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: invariantmonitor.CategoryInvariantViolation,
		Payload: json.RawMessage(fmt.Sprintf(
			`{"kind":%q,"offending_sha":%q,"head_sha":%q}`,
			invariantmonitor.KindForeignCommitOnBranch, c1, c3)),
	})

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true for a fan-out whose commits all carry child provenance")
	}
	if got := foreignViolationCount(au); got != 0 {
		t.Fatalf("clean fan-out emitted %d foreign_commit_on_branch entries, want 0", got)
	}
}

// TestReverifyBranchLineage_NoProvenanceCommitStillFlags is the load-bearing
// negative: the decomposition-aware ledger must not whitelist the branch
// wholesale. A commit with NO child_pushed/fixup_pushed provenance riding the
// shared fan-out branch (the real #797/#856 class) still fires
// foreign_commit_on_branch with that SHA.
func TestReverifyBranchLineage_NoProvenanceCommitStillFlags(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111"
	const c2 = "2222222222222222222222222222222222222222"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // no provenance anywhere

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, foreign, c2}},
	}
	gh := newReverifyGitHubClient(t, stub, c2)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	seedDecompositionChild(rr, au, runID, "child_pushed", c2)

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("expected clean=false for a no-provenance commit on the fan-out branch")
	}
	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch invariant_violation audit entry, got none")
	}
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != foreign {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, foreign)
	}
}

// TestReverifyBranchLineage_ChildFixupHeadAccepted: a decomposed child's
// fix-up pushes onto the same shared parent branch (the decomposed fixup
// branch is fishhawk/run-<shortID(decomposedFromRunID)>), so a child
// fixup_pushed head must attribute cleanly in the parent's ledger.
func TestReverifyBranchLineage_ChildFixupHeadAccepted(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111" // child implement commit
	const f1 = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" // child fix-up commit = tip

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, f1}},
	}
	gh := newReverifyGitHubClient(t, stub, f1)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	childID := seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &childID,
		Category: "fixup_pushed",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, f1)),
	})

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true when the tip is a child fixup_pushed head")
	}
	if got := foreignViolationCount(au); got != 0 {
		t.Fatalf("child-fixup fan-out emitted %d violations, want 0", got)
	}
}

// TestLineage_ChildEnumerationErrorAsymmetry pins the error-path asymmetry
// when the decomposition-child enumeration (ListRuns) fails: the detect path
// (ReverifyBranchLineage) FAILS OPEN — clean=true, no emit, never a false
// block on a lookup error — while the reset classifier
// (resolveLastRunAuthoredHead) FAILS CLOSED — ok=false, so an uncertain
// ledger can never drive a destructive force-update.
func TestLineage_ChildEnumerationErrorAsymmetry(t *testing.T) {
	runID := uuid.New()
	const head = "1111111111111111111111111111111111111111" // tip with no ledger entry

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {head}},
	}
	gh := newReverifyGitHubClient(t, stub, head)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	rr.listRunsErr = errors.New("list children boom")

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Error("detect path: child enumeration error should fail open (clean=true)")
	}
	if got := foreignViolationCount(au); got != 0 {
		t.Errorf("detect path emitted %d violations on a lookup error, want 0", got)
	}

	repo := githubclient.RepoRef{Owner: "x", Name: "y"}
	if _, _, _, ok := s.resolveLastRunAuthoredHead(context.Background(), runRow, forge.FromGitHubInstallationID(99), repo, head, 42); ok {
		t.Error("reset classifier: child enumeration error should fail closed (ok=false)")
	}
}

// childChainErrAudit wraps auditFake to fail ListForRunByCategory for ONE
// run ID (a child's chain) while delegating every other run's reads to the
// embedded fake — so a test can fail JUST a per-child ledger read (#1038)
// while the parent's own chain stays readable.
type childChainErrAudit struct {
	*auditFake
	errRunID uuid.UUID
	err      error
}

func (c *childChainErrAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if runID == c.errRunID {
		return nil, c.err
	}
	return c.auditFake.ListForRunByCategory(ctx, runID, category)
}

// TestReverifyBranchLineage_ChildChainReadErrorFailsOpen: a read error on a
// CHILD's audit chain marks the ledger incomplete, so the detect path fails
// open (clean=true, no emit) — a partial child ledger would false-flag the
// unreadable child's legitimate commit as foreign, exactly the false block
// this guard must never produce. The parent's own chain reads fine, proving
// the per-child branch (not the own-chain degrade) drives the verdict.
func TestReverifyBranchLineage_ChildChainReadErrorFailsOpen(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111" // readable child's commit
	const c2 = "2222222222222222222222222222222222222222" // unreadable child's commit

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, c2}},
	}
	gh := newReverifyGitHubClient(t, stub, c2)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	unreadable := seedDecompositionChild(rr, au, runID, "child_pushed", c2)
	s.cfg.AuditRepo = &childChainErrAudit{
		auditFake: au,
		errRunID:  unreadable,
		err:       errors.New("child chain read boom"),
	}

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Error("child chain read error should fail open (clean=true)")
	}
	if got := foreignViolationCount(au); got != 0 {
		t.Errorf("child chain read-error path emitted %d violations, want 0", got)
	}
}

// TestLineage_VouchedCommitClosesWriteReadSeam is the cross-layer
// assertion for the #1044 vouch path: it drives the SAME
// buildReportedHeadLedger path the merge reconciler's ReverifyBranchLineage
// uses, proving a vouched SHA RECORDED BY THE HANDLER (handleVouchCommit)
// is attributed clean by the detection core (the handler-write → ledger-read
// seam), while an UN-vouched foreign commit on the same branch still flags
// (fail-closed preserved). The vouch payload field is asserted via the
// shared lineageVouchedSHAField constant the handler writes — one literal,
// not two.
func TestLineage_VouchedCommitClosesWriteReadSeam(t *testing.T) {
	runID := uuid.New()
	const authoredHead = "1111111111111111111111111111111111111111"  // run's own PR-open head (ledger member)
	const vouchedCommit = "2222222222222222222222222222222222222222" // operator remediation commit, vouched
	const stillForeign = "ffffffffffffffffffffffffffffffffffffffff"  // never vouched → must still flag

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {authoredHead, vouchedCommit, stillForeign}},
	}
	gh := newReverifyGitHubClient(t, stub, stillForeign)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, authoredHead)),
	})

	// WRITE side of the seam: vouch the remediation commit via the handler.
	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: vouchedCommit, Reason: "sync-schemas output on the fan-out branch"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("vouch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	// The handler wrote the vouched SHA under the shared payload-field
	// constant — the literal the ledger READ side keys on.
	a := vouchAudit(au)
	if a == nil {
		t.Fatal("no operator_commit_vouched audit entry written")
	}
	var payloadMap map[string]any
	if err := json.Unmarshal(a.Payload, &payloadMap); err != nil {
		t.Fatalf("unmarshal vouch payload: %v", err)
	}
	if payloadMap[lineageVouchedSHAField] != vouchedCommit {
		t.Errorf("payload[%q] = %v, want %q", lineageVouchedSHAField, payloadMap[lineageVouchedSHAField], vouchedCommit)
	}

	// READ side of the seam: ReverifyBranchLineage builds the ledger that
	// now unions the vouched commit. The vouched commit is attributed clean
	// (it is NOT the offender); the never-vouched foreign commit still flags.
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("expected clean=false: a still-unvouched foreign commit must flag (fail-closed)")
	}
	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch entry for the unvouched commit")
	}
	var vp struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &vp); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if vp.OffendingSHA != stillForeign {
		t.Errorf("offending_sha = %q, want %q (the vouched commit must NOT be flagged)", vp.OffendingSHA, stillForeign)
	}
}

// TestLineage_VouchUnwedgesRun proves the full remediation: vouching the
// only foreign commit on the branch flips the merge-resolution re-check from
// clean=false to clean=true — exactly the verdict that lets the reconciler
// terminalize the run an operator remediation commit had wedged (#1044/#1043).
func TestLineage_VouchUnwedgesRun(t *testing.T) {
	runID := uuid.New()
	const authoredHead = "1111111111111111111111111111111111111111"
	const operatorCommit = "2222222222222222222222222222222222222222" // remediation commit = tip

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {authoredHead, operatorCommit}},
	}
	gh := newReverifyGitHubClient(t, stub, operatorCommit)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, _ := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, authoredHead)),
	})

	// Pre-vouch: the operator commit flags (wedged).
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("expected clean=false before vouching")
	}

	// Vouch it via the handler, then re-check: now clean.
	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: operatorCommit, Reason: "operator remediation"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("vouch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true after vouching the only foreign commit")
	}
}

// TestLineage_VouchOnDecompositionParent is the decomposition-parent
// variant: an operator vouches a remediation commit pushed on top of a
// shared fan-out branch against the PARENT run, and the parent's ledger —
// which already unions the children's reported heads — additionally unions
// the parent's vouch, so the merge reconciler's re-check on the parent
// returns clean.
func TestLineage_VouchOnDecompositionParent(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111"       // slice 1 child commit
	const c2 = "2222222222222222222222222222222222222222"       // slice 2 child commit (consolidated head)
	const opCommit = "3333333333333333333333333333333333333333" // operator remediation on top = tip

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, c2, opCommit}},
	}
	gh := newReverifyGitHubClient(t, stub, opCommit)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	// Parent's own chain holds the consolidated head; children carry their
	// own commits on their own chains.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "pull_request_opened",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, c2)),
	})
	seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	seedDecompositionChild(rr, au, runID, "child_pushed", c2)

	// Pre-vouch: the operator commit on the shared branch flags.
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); clean {
		t.Fatal("expected clean=false before vouching the operator commit")
	}

	// Vouch the operator commit against the PARENT run.
	w := postVouchCommit(t, s, runID,
		vouchCommitRequest{SHA: opCommit, Reason: "operator remediation on the fan-out branch"}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("vouch status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true after vouching the operator commit on the parent")
	}
}

func TestParsePRNumberFromURL(t *testing.T) {
	n := "https://github.com/x/y/pull/42"
	cases := []struct {
		in   *string
		want int
	}{
		{nil, 0},
		{ptr(""), 0},
		{ptr(n), 42},
		{ptr("https://github.com/x/y/pull/42/files"), 42},
		{ptr("https://github.com/x/y/pull/7#discussion_r1"), 7},
		{ptr("https://github.com/x/y/issues/42"), 0},
		{ptr("https://github.com/x/y/pull/notanumber"), 0},
	}
	for _, tc := range cases {
		if got := parsePRNumberFromURL(tc.in); got != tc.want {
			t.Errorf("parsePRNumberFromURL(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func ptr(s string) *string { return &s }

func mustPRBody(t *testing.T, headSHA string) []byte {
	t.Helper()
	b, err := json.Marshal(pullRequestBody{
		PRNumber:          42,
		PRURL:             "https://github.com/x/y/pull/42",
		Branch:            "fishhawk/run/stage",
		HeadSHA:           headSHA,
		BaseSHA:           "2222222222222222222222222222222222222222",
		Title:             "A change.",
		FilesChangedCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustChildPushBody(t *testing.T, headSHA string) []byte {
	t.Helper()
	b, err := json.Marshal(pullRequestBody{
		Outcome: "pushed",
		Branch:  "fishhawk/run/stage",
		HeadSHA: headSHA,
		BaseSHA: "2222222222222222222222222222222222222222",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustFixupBody(t *testing.T, headSHA string) []byte {
	t.Helper()
	b, err := json.Marshal(pullRequestBody{
		Outcome: "fixup_pushed",
		Branch:  "fishhawk/run/stage",
		HeadSHA: headSHA,
		BaseSHA: "2222222222222222222222222222222222222222",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mustSlicesIntegratedPayload renders a slices_integrated audit payload
// byte-shaped exactly as Orchestrator.emitSlicesIntegrated writes it (#1459):
// the four fields child_run_ids / consolidated_branch / slice_count /
// integration_commit_shas. Only integration_commit_shas drives the lineage
// ledger, but the test seeds the real shape so a future field rename in the
// emitter surfaces here.
func mustSlicesIntegratedPayload(t *testing.T, integrationSHAs []string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"child_run_ids":           []string{},
		"consolidated_branch":     "fishhawk/run-abc",
		"slice_count":             len(integrationSHAs),
		"integration_commit_shas": integrationSHAs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestVerifyBranchLineage_ConsolidatedParentFixup_IntegrationMergesAttributed
// is the #1459 cross-boundary regression: a fix-up on a decomposed parent that
// has already consolidated. The parent's branch carries the "Integrate slice N"
// merge commits the fan-in created, recorded in the slices_integrated entry's
// integration_commit_shas. Before the fix the reported-head ledger had no
// knowledge of those merges, so CompareCommits(base, head) read them as foreign
// and the fix-up failed category-B. With the integration-aware ledger every
// commit attributes and the guard passes. The fix-up head is the only commit
// the seed covers; the integration merges attribute ONLY via slices_integrated,
// so this is the load-bearing assertion that the new ledger union works.
func TestVerifyBranchLineage_ConsolidatedParentFixup_IntegrationMergesAttributed(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const i0 = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a" // integrate slice 0 merge
	const i1 = "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b" // integrate slice 1 merge
	const f1 = "0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c" // prior fix-up head
	const f2 = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d" // current fix-up head (report)

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {i0, i1, f1, f2}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	// A prior fix-up head on the parent's own chain (attributes f1).
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "fixup_pushed",
		Payload:  json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, f1)),
	})
	// The fan-in's slices_integrated entry naming the two integration merges —
	// the ONLY provenance for i0/i1.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "slices_integrated",
		Payload:  mustSlicesIntegratedPayload(t, []string{i0, i1}),
	})

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f2, 42); !ok {
		t.Fatal("expected ok=true: the integration merges must attribute via slices_integrated")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation on a consolidated-parent fix-up: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was failed despite a clean consolidated-parent fix-up")
	}
}

// TestVerifyBranchLineage_UnrecordedIntegrationCommitStillFlags is the
// fail-CLOSED guard for #1459: the integration-aware ledger must NOT whitelist
// every integration-shaped commit. A commit on the consolidated branch that no
// slices_integrated entry records still fires foreign_commit_on_branch with
// that SHA and fails the stage category-B.
func TestVerifyBranchLineage_UnrecordedIntegrationCommitStillFlags(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const i0 = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"      // recorded integration merge
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // NOT in any slices_integrated entry
	const f2 = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"      // fix-up head (report)

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {i0, foreign, f2}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	// slices_integrated records ONLY i0 — foreign has no provenance anywhere.
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "slices_integrated",
		Payload:  mustSlicesIntegratedPayload(t, []string{i0}),
	})

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f2, 42); ok {
		t.Fatal("expected ok=false: an integration-shaped commit absent from slices_integrated is foreign")
	}
	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch invariant_violation, got none")
	}
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != foreign {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, foreign)
	}
	if !transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was not failed for an unattributable integration-shaped commit")
	}
}

// TestVerifyBranchLineage_SlicesIntegratedReadErrorFailsOpen is the fail-OPEN
// guard for #1459: a ListForRunByCategory error on the slices_integrated
// category marks the ledger incomplete, so the guard SKIPS (returns ok=true)
// rather than enforcing against a partial ledger and false-blocking a clean
// run. The branch carries a commit that WOULD flag against a complete ledger,
// proving the pass is the incomplete-ledger skip and not coincidental
// attribution. Mirrors the existing head/vouch/child read-error fail-open
// contract.
func TestVerifyBranchLineage_SlicesIntegratedReadErrorFailsOpen(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const i0 = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // would flag if the ledger were complete
	const f2 = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {i0, foreign, f2}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	// Fail ONLY the slices_integrated read; every other category delegates to
	// au and stays readable, so the ledger is incomplete solely because of the
	// integration-category read error.
	s.cfg.AuditRepo = &categoryErrAudit{
		auditFake: au,
		errFor:    map[string]error{lineageIntegrationLedgerCategory: errors.New("slices_integrated read boom")},
	}

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f2, 42); !ok {
		t.Fatal("expected ok=true: an incomplete ledger must fail open (skip), never false-block")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("fail-open path must not emit a violation: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("fail-open path must not fail the stage")
	}
}

// mustIntegrationCommitRecordedPayload renders an integration_commit_recorded
// audit payload byte-shaped exactly as Orchestrator.emitIntegrationCommitRecorded
// writes it (#1806): merge_sha / slice_index / child_run_id / consolidated_branch.
// Only merge_sha drives the lineage ledger, but the test seeds the real shape so
// a future field rename in the emitter surfaces here.
func mustIntegrationCommitRecordedPayload(t *testing.T, mergeSHA string, sliceIndex int) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"merge_sha":           mergeSHA,
		"slice_index":         sliceIndex,
		"child_run_id":        uuid.New().String(),
		"consolidated_branch": "fishhawk/run-abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestVerifyBranchLineage_IntegrationCommitRecordedAttributes crosses the
// emitter->reader merge_sha seam for #1806: an integration merge recorded ONLY
// via integration_commit_recorded (with NO slices_integrated entry — the
// partial/re-entrant fan-in that never fired the terminal emit) must attribute
// on a parent fix-up. The merge SHA is the only commit the seed doesn't cover,
// so a pass proves the new incremental-category union is load-bearing.
func TestVerifyBranchLineage_IntegrationCommitRecordedAttributes(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const i0 = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a" // integrate slice 0 merge (recorded incrementally)
	const f2 = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d" // current fix-up head (report)

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {i0, f2}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	// The incremental integration_commit_recorded entry naming i0 — the ONLY
	// provenance for it (no slices_integrated entry exists, mirroring the
	// partial-fan-in shape a26835f7 that never fired the terminal emit).
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: "integration_commit_recorded",
		Payload:  mustIntegrationCommitRecordedPayload(t, i0, 0),
	})

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f2, 42); !ok {
		t.Fatal("expected ok=true: an integration merge recorded via integration_commit_recorded must attribute")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation on an incrementally-recorded integration merge: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was failed despite an attributable integration merge")
	}
}

// TestVerifyBranchLineage_IntegrationCommitRecordedReadErrorFailsOpen is the
// fail-OPEN guard for #1806: a ListForRunByCategory error on the new
// integration_commit_recorded category marks the ledger incomplete, so the
// guard SKIPS (ok=true) rather than enforcing against a partial ledger. The
// branch carries a commit that WOULD flag against a complete ledger, proving
// the pass is the incomplete-ledger skip. Mirrors the slices_integrated
// read-error fail-open contract.
func TestVerifyBranchLineage_IntegrationCommitRecordedReadErrorFailsOpen(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const i0 = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // would flag if the ledger were complete
	const f2 = "0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d0d"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {i0, foreign, f2}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	// Fail ONLY the integration_commit_recorded read; every other category
	// delegates to au and stays readable, so the ledger is incomplete solely
	// because of the new-category read error.
	s.cfg.AuditRepo = &categoryErrAudit{
		auditFake: au,
		errFor:    map[string]error{lineageIntegrationCommitCategory: errors.New("integration_commit_recorded read boom")},
	}

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f2, 42); !ok {
		t.Fatal("expected ok=true: an incomplete ledger must fail open (skip), never false-block")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("fail-open path must not emit a violation: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("fail-open path must not fail the stage")
	}
}

// TestLineage_FixupExpectedHeadAfterScenarioPush (E72.4 / #3328): the
// acceptance runner's scenario-corpus commit is run lineage — lineageLedgerCategories
// admits acceptance_scenarios_pushed, so the reported-head resolvers see the
// scenario head as the run's newest tip.
func TestLineage_FixupExpectedHeadAfterScenarioPush(t *testing.T) {
	found := false
	for _, c := range lineageLedgerCategories {
		if c == "acceptance_scenarios_pushed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("lineageLedgerCategories = %v, want acceptance_scenarios_pushed", lineageLedgerCategories)
	}
	runID, stageID := uuid.New(), uuid.New()
	au := newAuditFake()
	rr := newPromptRunRepo()
	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au, RunRepo: rr})
	ts := time.Now()
	seedHeadEntry(au, runID, nil, "pull_request_opened", 1, map[string]any{"head_sha": "prhead", "branch": "fishhawk/run-x/stage-y", "pr_number": 742})
	au.seeded[len(au.seeded)-1].Timestamp = ts
	seedHeadEntry(au, runID, &stageID, "acceptance_scenarios_pushed", 2, map[string]any{"head_sha": "scenariohead", "branch": "fishhawk/run-x/stage-y"})
	au.seeded[len(au.seeded)-1].Timestamp = ts.Add(time.Second)
	if got := s.resolveNewestReportedHeadSHA(context.Background(), runID, stageID, "fixup_expected_head_sha"); got != "scenariohead" {
		t.Errorf("newest reported head = %q, want scenariohead", got)
	}
}

// TestVerifyBranchLineage_AdmitsScenarioCommitParent (E72.4 / #3328): a fix-up
// pushed on top of the scenario-corpus commit is clean lineage — the scenario
// head is a ledger member, so it is not a foreign commit.
func TestVerifyBranchLineage_AdmitsScenarioCommitParent(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const h1 = "1111111111111111111111111111111111111111" // PR-open head
	const hs = "3333333333333333333333333333333333333333" // scenario-corpus commit
	const h2 = "2222222222222222222222222222222222222222" // fix-up head
	stub := &lineageGitHub{baseRef: "main", headSHA: h2, commitsByBase: map[string][]string{"main": {h1, hs, h2}}}
	gh := newLineageGitHubClient(t, stub)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99), PullRequestURL: &prURL}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement, State: run.StageStateRunning, RequiresApproval: true}
	s, sf, au, _ := newLineageServer(t, gh, runRow, stage)
	au.seeded = append(au.seeded,
		&audit.Entry{RunID: &runID, Category: "pull_request_opened", Payload: json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, h1))},
		&audit.Entry{RunID: &runID, Category: "acceptance_scenarios_pushed", Payload: json.RawMessage(fmt.Sprintf(`{"head_sha":%q}`, hs))},
	)
	priv, _ := sf.issue(t, runID)
	w := shipPRRequest(t, s, runID, stageID, priv, mustFixupBody(t, h2), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	s.waitBackgroundReviews()
	if v := foreignViolation(au); v != nil {
		t.Fatalf("scenario-corpus commit flagged as foreign: %+v", v)
	}
}

// --- #3673: the ADR-035 ledger attributes the runner's conflict-resolution merge ---

// mustConflictResolutionPushedPayload renders the payload
// succeedConflictResolutionPushStage writes for a SUCCESSFUL pass. Only head_sha
// drives the ledger, but the real shape is seeded so a future field rename in the
// writer surfaces here.
func mustConflictResolutionPushedPayload(t *testing.T, headSHA string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"run_id": uuid.New().String(), "stage_id": uuid.New().String(),
		"branch": "fishhawk/run-abc", "head_sha": headSHA, "base_sha": "pre",
		"files_changed_count": 2, "auth_method": "stage_key",
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestVerifyBranchLineage_ConflictResolutionMergeAttributed is the #3673 ledger
// regression: a LATER fix-up report on a run whose branch already carries the
// merge commit a successful conflict-resolution pass pushed. The merge commit's
// ONLY provenance is the conflict_resolution_pushed entry — the PR-open entry
// names the agent head and the report seeds only the fix-up head — so this is the
// load-bearing assertion that the new ledger member works. Counterfactual:
// dropping auditcomplete.CategoryConflictResolutionPushed from
// lineageLedgerCategories turns this RED with the stage failed category-B.
func TestVerifyBranchLineage_ConflictResolutionMergeAttributed(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const a = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a" // PR-open (agent) head
	const m = "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b" // conflict-resolution merge commit
	const f = "0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c" // the current fix-up head (report)

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {a, m, f}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	seedRunHeadEntry(au, runID, "pull_request_opened", a, 1)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: CategoryConflictResolutionPushed,
		Payload:  mustConflictResolutionPushedPayload(t, m),
	})

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f, 42); !ok {
		t.Fatal("expected ok=true: the conflict-resolution merge must attribute via conflict_resolution_pushed")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("unexpected violation after a successful conflict-resolution pass: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was failed despite an attributable conflict-resolution merge commit")
	}
}

// TestVerifyBranchLineage_UnrecordedCommitAfterPassStillFlags is the fail-CLOSED
// ANTI-VACUITY control (not a counterfactual vehicle): admitting the merge commit
// must not launder the branch. A commit no category records still fires
// foreign_commit_on_branch naming that SHA and fails the stage category-B. This
// arm stays GREEN both before and after the change.
func TestVerifyBranchLineage_UnrecordedCommitAfterPassStillFlags(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const a = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	const m = "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // recorded by nothing
	const f = "0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {a, m, foreign, f}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	seedRunHeadEntry(au, runID, "pull_request_opened", a, 1)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &runID,
		Category: CategoryConflictResolutionPushed,
		Payload:  mustConflictResolutionPushedPayload(t, m),
	})

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f, 42); ok {
		t.Fatal("expected ok=false: a commit recorded by no category is foreign")
	}
	v := foreignViolation(au)
	if v == nil {
		t.Fatal("expected a foreign_commit_on_branch invariant_violation, got none")
	}
	var payload struct {
		OffendingSHA string `json:"offending_sha"`
	}
	if err := json.Unmarshal(v.Payload, &payload); err != nil {
		t.Fatalf("unmarshal violation payload: %v", err)
	}
	if payload.OffendingSHA != foreign {
		t.Errorf("offending_sha = %q, want %q", payload.OffendingSHA, foreign)
	}
	if !transitionedTo(rr, run.StageStateFailed) {
		t.Error("stage was not failed for an unattributable commit")
	}
}

// TestReverifyBranchLineage_ChildConflictResolutionHeadAccepted is the
// child-chain arm: a pass authorized on a decomposition CHILD's implement stage
// pushes its merge commit to the SHARED parent branch, and the entry lands on the
// CHILD's chain. Counterfactual: dropping
// auditcomplete.CategoryConflictResolutionPushed from
// lineageChildLedgerCategories turns this RED.
func TestReverifyBranchLineage_ChildConflictResolutionHeadAccepted(t *testing.T) {
	runID := uuid.New()
	const c1 = "1111111111111111111111111111111111111111" // child implement commit
	const m = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"  // child conflict-resolution merge = tip

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {c1, m}},
	}
	gh := newReverifyGitHubClient(t, stub, m)
	prURL := "https://github.com/x/y/pull/42"
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning,
		InstallationID: instID(99), PullRequestURL: &prURL}
	s, _, au, rr := newLineageServer(t, gh, runRow, &run.Stage{ID: uuid.New(), RunID: runID})
	childID := seedDecompositionChild(rr, au, runID, "child_pushed", c1)
	au.seeded = append(au.seeded, &audit.Entry{
		RunID:    &childID,
		Category: CategoryConflictResolutionPushed,
		Payload:  mustConflictResolutionPushedPayload(t, m),
	})

	if clean := s.ReverifyBranchLineage(context.Background(), runID, 42); !clean {
		t.Fatal("expected clean=true when the tip is a child conflict_resolution_pushed head")
	}
	if got := foreignViolationCount(au); got != 0 {
		t.Fatalf("child conflict-resolution fan-out emitted %d violations, want 0", got)
	}
}

// TestVerifyBranchLineage_ConflictResolutionReadErrorFailsOpen is the fail-OPEN
// guard: a ListForRunByCategory error on the conflict_resolution_pushed category
// marks the ledger incomplete, so the guard SKIPS (ok=true) rather than enforcing
// against a partial ledger and false-blocking a clean run. The branch carries a
// commit that WOULD flag against a complete ledger, proving the pass is the
// incomplete-ledger skip and not coincidental attribution.
func TestVerifyBranchLineage_ConflictResolutionReadErrorFailsOpen(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	const a = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	const foreign = "ffffffffffffffffffffffffffffffffffffffff" // would flag if the ledger were complete
	const f = "0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c"

	stub := &lineageGitHub{
		baseRef:       "main",
		commitsByBase: map[string][]string{"main": {a, foreign, f}},
	}
	gh := newLineageGitHubClient(t, stub)
	runRow := &run.Run{ID: runID, Repo: "x/y", State: run.StateRunning, InstallationID: instID(99)}
	stage := &run.Stage{ID: stageID, RunID: runID, Type: run.StageTypeImplement,
		State: run.StageStateRunning, RequiresApproval: true}
	s, _, au, rr := newLineageServer(t, gh, runRow, stage)
	seedRunHeadEntry(au, runID, "pull_request_opened", a, 1)
	// Fail ONLY the conflict_resolution_pushed read; every other category stays
	// readable, so the ledger is incomplete solely because of the new member.
	s.cfg.AuditRepo = &categoryErrAudit{
		auditFake: au,
		errFor:    map[string]error{CategoryConflictResolutionPushed: errors.New("conflict_resolution_pushed read boom")},
	}

	if ok := s.verifyBranchLineage(context.Background(), runID, stage, f, 42); !ok {
		t.Fatal("expected ok=true: an incomplete ledger must fail open (skip), never false-block")
	}
	if v := foreignViolation(au); v != nil {
		t.Fatalf("fail-open path must not emit a violation: %+v", v)
	}
	if transitionedTo(rr, run.StageStateFailed) {
		t.Error("fail-open path must not fail the stage")
	}
}

// vouchEvidenceAudit shares one clock and sequence across seeds, orchestrator
// writes and handler appends. The ordinary auditFake drops actor provenance.
// A read hook can fault only the evidence read after earlier ledger reads.
type vouchEvidenceAudit struct {
	*orderedAuditFake
	readMu sync.Mutex
	reads  []string
	onRead func(uuid.UUID, string, []*audit.Entry) ([]*audit.Entry, error)
}

func newVouchEvidenceAudit() *vouchEvidenceAudit {
	return &vouchEvidenceAudit{orderedAuditFake: newOrderedAuditFake()}
}

func (a *vouchEvidenceAudit) recordEvidence(p audit.ChainAppendParams) *audit.Entry {
	a.seqMu.Lock()
	defer a.seqMu.Unlock()
	a.seq++
	e := &audit.Entry{
		ID: uuid.New(), RunID: &p.RunID, StageID: p.StageID, Sequence: a.seq,
		Category: p.Category, Timestamp: p.Timestamp, Payload: p.Payload,
		ActorKind: p.ActorKind, ActorSubject: p.ActorSubject,
	}
	a.entries = append(a.entries, e)
	return e
}

func (a *vouchEvidenceAudit) seed(t *testing.T, id uuid.UUID, category string, actor audit.ActorKind, payload map[string]any) int64 {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return a.recordEvidence(audit.ChainAppendParams{
		RunID: id, Category: category, ActorKind: &actor, Timestamp: time.Now().UTC(), Payload: raw,
	}).Sequence
}

func (a *vouchEvidenceAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if _, err := a.auditFake.AppendChained(ctx, p); err != nil {
		return nil, err
	}
	return a.recordEvidence(p), nil
}

func (a *vouchEvidenceAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	a.readMu.Lock()
	defer a.readMu.Unlock()
	a.reads = append(a.reads, category)
	rows, err := a.orderedAuditFake.ListForRunByCategory(ctx, id, category)
	if a.onRead != nil && err == nil {
		return a.onRead(id, category, rows)
	}
	return rows, err
}

type vouchEvidenceRuns struct {
	*promptRunRepo
	failProbe bool
}

func (r *vouchEvidenceRuns) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	rows, err := r.promptRunRepo.ListRuns(ctx, f)
	if r.failProbe && f.Limit == 1 && f.DecomposedFrom != nil {
		return rows, errors.New("child probe unavailable")
	}
	return rows, err
}

const (
	evidenceURL   = "https://github.com/example/widget/pull/5943"
	evidenceBase  = "release/x"
	evidenceTip   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	evidenceMerge = "ab209cc700000000000000000000000000000000"
	evidenceFold  = "cccccccccccccccccccccccccccccccccccccccc"
)

type vouchEvidenceFixture struct {
	run, child *run.Run
	runs       *vouchEvidenceRuns
	audit      *vouchEvidenceAudit
	head       string
	number     int
}

func newVouchEvidenceFixture() *vouchEvidenceFixture {
	url, index := evidenceURL, 0
	parent := &run.Run{ID: uuid.New(), State: run.StateRunning, Repo: "example/widget", PullRequestURL: &url, InstallationID: instID(42)}
	child := &run.Run{ID: uuid.New(), State: run.StateSucceeded, Repo: parent.Repo, DecomposedFrom: &parent.ID, SliceIndex: &index}
	runs := &vouchEvidenceRuns{promptRunRepo: newPromptRunRepo()}
	runs.getRuns[parent.ID], runs.getRuns[child.ID] = parent, child
	return &vouchEvidenceFixture{run: parent, child: child, runs: runs, audit: newVouchEvidenceAudit(),
		head: orchestrator.ConsolidatedBranch(parent.ID), number: 5943}
}

func (f *vouchEvidenceFixture) wave() map[string]any {
	return map[string]any{
		"child_run_ids": []string{f.child.ID.String()}, "slice_count": 1,
		"consolidated_branch": f.head, "integration_commit_shas": []string{evidenceMerge},
		"base_ref": evidenceBase, "base_sha": evidenceTip, "base_fold_outcome": "created_at_tip",
	}
}

func (f *vouchEvidenceFixture) fold() map[string]any {
	return map[string]any{"kind": "base_fold", "merge_sha": evidenceFold, "consolidated_branch": f.head,
		"base_ref": evidenceBase, "base_sha": evidenceTip}
}

func (f *vouchEvidenceFixture) slice() map[string]any {
	return map[string]any{"merge_sha": evidenceMerge, "consolidated_branch": f.head, "slice_index": 0, "child_run_id": f.child.ID.String()}
}

func (f *vouchEvidenceFixture) rebase() map[string]any {
	return map[string]any{"run_id": f.run.ID.String(), "branch": f.head, "base_ref": evidenceBase, "pr_number": f.number}
}

func (f *vouchEvidenceFixture) seed(t *testing.T, category string, p map[string]any) int64 {
	t.Helper()
	return f.audit.seed(t, f.run.ID, category, audit.ActorSystem, p)
}

func (f *vouchEvidenceFixture) resolve(t *testing.T) vouchBaseEvidence {
	t.Helper()
	s := &Server{cfg: Config{RunRepo: f.runs, AuditRepo: f.audit}}
	before := len(f.audit.appended)
	got := s.resolveVouchBaseEvidence(t.Context(), f.run, f.number)
	if len(f.audit.appended) != before {
		t.Fatal("read-only resolver appended to the audit chain")
	}
	return got
}

func (f *vouchEvidenceFixture) accept(t *testing.T, ref, source string, width int, seqs ...int64) {
	t.Helper()
	got := f.resolve(t)
	if got.Refusal != "" || got.BaseRef != ref || got.HeadRef != f.head || got.Source != source ||
		got.ObjectIDWidth != width || !slices.Equal(got.Sequences, seqs) {
		t.Fatalf("evidence = %+v, want %s on %s via %s %v (width %d)", got, ref, f.head, source, seqs, width)
	}
}

func (f *vouchEvidenceFixture) reject(t *testing.T, reason vouchEvidenceRefusal, last string) {
	t.Helper()
	got := f.resolve(t)
	if got.Refusal != reason || got.BaseRef != "" {
		t.Fatalf("refusal=%q base=%q, want %q and no base", got.Refusal, got.BaseRef, reason)
	}
	var read string
	if n := len(f.audit.reads); n > 0 {
		read = f.audit.reads[n-1]
	}
	if read != last {
		t.Fatalf("reads %v, want last category %q", f.audit.reads, last)
	}
}

// No network or live PR data. The real orchestrator selects the base, calls
// the forge, and writes each entry the resolver will consume.
type evidenceForge struct {
	orchestrator.GitHubAPI
	existing bool
	calls    []string
}

func (g *evidenceForge) GetBranchSHA(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch string) (string, bool, error) {
	g.calls = append(g.calls, "read "+branch)
	if branch == evidenceBase {
		return evidenceTip, true, nil
	}
	return strings.Repeat("a", 40), g.existing, nil
}

func (g *evidenceForge) CreateRef(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch, sha string) error {
	g.calls = append(g.calls, "create "+branch+" "+sha)
	return nil
}

func (g *evidenceForge) MergeBranch(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, base, head, _ string) (string, error) {
	g.calls = append(g.calls, "merge "+base+" "+head)
	if head == evidenceTip {
		return evidenceFold, nil
	}
	return evidenceMerge, nil
}

func (*evidenceForge) ListOpenPullRequestsByHead(context.Context, forge.CredentialScope, forge.RepoRef, string, string) ([]forge.PullRequest, error) {
	return []forge.PullRequest{{Number: 5943, HTMLURL: evidenceURL}}, nil
}

func testVouchEvidenceEmitters(t *testing.T, existing, open bool) {
	f := newVouchEvidenceFixture()
	gh := &evidenceForge{existing: existing}
	o := &orchestrator.Orchestrator{Runs: f.runs, Audit: f.audit, GitHub: gh, DefaultBranch: defaultbranch.Static(evidenceBase)}
	if conflict, err := o.IntegrateSlices(t.Context(), f.run.ID); conflict != nil || err != nil {
		t.Fatalf("IntegrateSlices: conflict=%+v err=%v", conflict, err)
	}
	calls := []string{"read " + evidenceBase, "read " + f.head}
	if !existing {
		calls = append(calls, "create "+f.head+" "+evidenceTip)
	}
	calls = append(calls, "merge "+f.head+" "+orchestrator.SliceBranch(f.run.ID, 0))
	if existing {
		calls = append(calls, "merge "+f.head+" "+evidenceTip)
	}
	if !slices.Equal(gh.calls, calls) {
		t.Fatalf("forge calls = %v, want %v", gh.calls, calls)
	}
	if open {
		f.run.PullRequestURL = nil
		impl := &run.Stage{RunID: f.run.ID, ID: uuid.New(), Type: run.StageTypeImplement, State: run.StageStateSucceeded}
		review := &run.Stage{RunID: f.run.ID, ID: uuid.New(), Sequence: 1, Type: run.StageTypeReview, ExecutorKind: run.ExecutorHuman, State: run.StageStatePending}
		f.runs.getStages[review.ID] = review
		f.runs.stagesByRunID = map[uuid.UUID][]*run.Stage{f.run.ID: {impl, review}}
		if _, err := o.Advance(t.Context(), f.run.ID); err != nil {
			t.Fatal(err)
		}
		rows := f.audit.snapshot(f.run.ID, "consolidated_pr_opened")
		if len(rows) != 1 || rows[0].StageID == nil || *rows[0].StageID != review.ID ||
			rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorSystem || rows[0].Sequence != 3 ||
			!jsonValueEqual(t, rows[0].Payload, []byte(`{"pull_request_url":"`+evidenceURL+`"}`)) {
			t.Fatalf("unexpected review opening: %+v", rows)
		}
	}
	entries := f.audit.snapshot(f.run.ID, "")
	check := func(i int, category string, want map[string]any) {
		t.Helper()
		raw, err := json.Marshal(want)
		if err != nil || i >= len(entries) {
			t.Fatalf("missing %s at %d or invalid expectation: %v", category, i, err)
		}
		e := entries[i]
		if e.Category != category || e.Sequence != int64(i+1) || e.RunID == nil || *e.RunID != f.run.ID ||
			e.ActorKind == nil || *e.ActorKind != audit.ActorSystem || e.StageID != nil || !jsonValueEqual(t, e.Payload, raw) {
			t.Fatalf("entry %+v payload %s, want parent system %s %s", e, e.Payload, category, raw)
		}
	}
	check(0, "integration_commit_recorded", f.slice())
	wave := f.wave()
	if existing {
		check(1, "integration_commit_recorded", f.fold())
		wave["base_fold_outcome"] = "merged"
		wave["integration_commit_shas"] = []string{evidenceMerge, evidenceFold}
		check(2, "slices_integrated", wave)
		f.accept(t, evidenceBase, "slices_integrated+base_fold", 40, 2, 3)
	} else {
		check(1, "slices_integrated", wave)
		f.accept(t, evidenceBase, "slices_integrated", 40, 2)
	}
}

func TestResolveVouchBaseEvidence(t *testing.T) {
	t.Run("real-slices", func(t *testing.T) { testVouchEvidenceEmitters(t, false, false) })
	t.Run("real-fold", func(t *testing.T) { testVouchEvidenceEmitters(t, true, false) })
	t.Run("real-opening", func(t *testing.T) { testVouchEvidenceEmitters(t, false, true) })
	testVouchEvidenceSources(t)
	testVouchEvidenceIdentity(t)
	testVouchEvidenceRows(t)
	testVouchEvidencePayloads(t)
	t.Run("invalid-ref", func(t *testing.T) {
		for name, ref := range map[string]string{
			"blank": "", "whitespace": " release/x", "unsafe-component": "release/.bad",
			"too-long": strings.Repeat("x", maxPersistBranchBytes+1), "object-id": evidenceTip,
			"HEAD": "HEAD", "refs-prefix": "refs/heads/release/x", "remote-prefix": "remotes/upstream/x",
			"origin-prefix": "origin/release/x", "self-target": "",
		} {
			t.Run(name, func(t *testing.T) {
				f := newVouchEvidenceFixture()
				if name == "self-target" {
					ref = f.head
				}
				wave, fold, rebase := f.wave(), f.fold(), f.rebase()
				wave["base_ref"], fold["base_ref"], rebase["base_ref"] = ref, ref, ref
				f.seed(t, "slices_integrated", wave)
				f.seed(t, "integration_commit_recorded", fold)
				f.seed(t, CategoryBranchRebased, rebase)
				f.reject(t, vouchBadBaseRef, "slices_integrated")
			})
		}
	})
}

func testVouchEvidenceSources(t *testing.T) {
	for _, name := range []string{
		"slices-only", "fold-only", "repeated-wave", "later-tip", "no-op-wave", "zero-index",
		"fold-conflict-metadata", "missing-optional-opening", "after-fixup", "changed-declaration",
		"user-rebase", "system-rebase", "both-sources", "sha256",
	} {
		t.Run(name, func(t *testing.T) {
			f := newVouchEvidenceFixture()
			wave := f.wave()
			switch name {
			case "fold-only":
				f.seed(t, "integration_commit_recorded", f.fold())
				f.accept(t, evidenceBase, "base_fold", 40, 1)
				return
			case "both-sources":
				f.seed(t, "integration_commit_recorded", f.fold())
				wave["base_sha"] = strings.Repeat("d", 40)
				f.seed(t, "slices_integrated", wave)
				f.seed(t, "integration_commit_recorded", f.fold())
				f.accept(t, evidenceBase, "slices_integrated+base_fold", 40, 1, 2, 3)
				return
			case "repeated-wave", "later-tip":
				f.seed(t, "slices_integrated", wave)
				if name == "later-tip" {
					wave["base_sha"] = strings.Repeat("D", 40)
				}
				f.seed(t, "slices_integrated", wave)
				f.accept(t, evidenceBase, "slices_integrated", 40, 1, 2)
				return
			case "no-op-wave":
				wave["integration_commit_shas"] = []string{}
				wave["base_fold_outcome"] = "not_attempted"
			case "zero-index", "missing-optional-opening":
				f.seed(t, "integration_commit_recorded", f.slice())
			case "fold-conflict-metadata":
				wave["base_fold_outcome"] = "conflict"
				wave["base_fold_conflict"] = map[string]any{"base_attribution": "unavailable"}
			case "changed-declaration":
				wave["base_ref"] = "release/y"
				f.seed(t, "slices_integrated", wave)
				f.accept(t, "release/y", "slices_integrated", 40, 1)
				return
			case "sha256":
				wave["integration_commit_shas"] = []string{strings.Repeat("A", 64)}
				wave["base_sha"] = strings.Repeat("b", 64)
				f.seed(t, "slices_integrated", wave)
				f.accept(t, evidenceBase, "slices_integrated", 64, 1)
				return
			}
			seq := f.seed(t, "slices_integrated", wave)
			switch name {
			case "zero-index":
				f.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": evidenceURL})
			case "after-fixup":
				f.audit.seed(t, f.run.ID, "fixup_pushed", audit.ActorAgent, map[string]any{
					"head_sha": evidenceFold, "branch": f.head, "base_ref": "other",
				})
			case "user-rebase":
				f.audit.seed(t, f.run.ID, CategoryBranchRebased, audit.ActorUser, f.rebase())
			case "system-rebase":
				f.seed(t, CategoryBranchRebased, f.rebase())
			}
			f.accept(t, evidenceBase, "slices_integrated", 40, seq)
		})
	}
}

// Also usable by the HTTP table. Every unsupported history has a plausible
// prior and branch. The resolver has no graph or forge input.
func vouchUnsupportedHistory(t *testing.T, f *vouchEvidenceFixture, name string) (vouchEvidenceRefusal, string) {
	t.Helper()
	report := map[string]any{"head_sha": evidenceMerge, "branch": f.head, "base_ref": evidenceBase, "pr_number": f.number}
	f.audit.seed(t, f.run.ID, "fixup_pushed", audit.ActorAgent, report)
	switch name {
	case "standalone", "no-children", "child-with-children", "child-list-error":
		if name != "standalone" {
			f.seed(t, "slices_integrated", f.wave())
		}
		switch name {
		case "child-with-children":
			other := uuid.New()
			f.run.DecomposedFrom = &other
		case "child-list-error":
			f.runs.failProbe = true
		default:
			delete(f.runs.getRuns, f.child.ID)
		}
		return vouchNotParent, ""
	case "child-only":
		f.audit.seed(t, f.child.ID, "slices_integrated", audit.ActorSystem, f.wave())
	case "opening-only", "adopted-no-proof":
		f.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": evidenceURL})
		if name == "adopted-no-proof" {
			f.seed(t, "integration_commit_recorded", f.slice())
		}
	case "held-resume-no-proof", "mixed-origins":
		if name == "mixed-origins" {
			f.seed(t, "slices_integrated", f.wave())
		} else {
			f.seed(t, "push_checkpoint", report)
		}
		f.audit.seed(t, f.run.ID, "pull_request_opened", audit.ActorAgent, report)
		return vouchMixedOrigins, "pull_request_opened"
	case "plain-slice-only":
		f.seed(t, "integration_commit_recorded", f.slice())
	case "rebase-only":
		f.seed(t, CategoryBranchRebased, f.rebase())
		return vouchRebaseMismatch, CategoryBranchRebased
	case "conflict-only":
		f.seed(t, "slice_integration_conflict", f.wave())
	case "missing-all":
		// Only the reported prior.
	default:
		t.Fatalf("unhandled history %q", name)
	}
	return vouchMissingBase, CategoryBranchRebased
}

func testVouchEvidenceIdentity(t *testing.T) {
	t.Run("pinned-opening", func(t *testing.T) {
		f := newVouchEvidenceFixture()
		other := "https://github.com/example/widget/pull/7"
		f.seed(t, "slices_integrated", f.wave())
		f.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": other})
		f.audit.onRead = func(_ uuid.UUID, _ string, rows []*audit.Entry) ([]*audit.Entry, error) {
			*f.run.PullRequestURL = other
			return rows, nil
		}
		f.reject(t, vouchOpeningMismatch, "consolidated_pr_opened")
	})
	t.Run("nil-run", func(t *testing.T) {
		f := newVouchEvidenceFixture()
		f.run = nil
		f.reject(t, vouchNotParent, "")
	})
	t.Run("nil-audit", func(t *testing.T) {
		f := newVouchEvidenceFixture()
		s := &Server{cfg: Config{RunRepo: f.runs}}
		if got := s.resolveVouchBaseEvidence(t.Context(), f.run, f.number); got.Refusal != vouchEvidenceRead || got.BaseRef != "" {
			t.Fatalf("nil audit returned %+v", got)
		}
	})
	for _, name := range []string{"standalone", "no-children", "child-with-children", "child-list-error", "child-only",
		"adopted-no-proof", "held-resume-no-proof", "opening-only", "mixed-origins", "plain-slice-only",
		"rebase-only", "conflict-only", "missing-all"} {
		t.Run(name, func(t *testing.T) {
			f := newVouchEvidenceFixture()
			reason, last := vouchUnsupportedHistory(t, f, name)
			f.reject(t, reason, last)
		})
	}
	for _, tc := range []struct {
		name, url string
		number    int
	}{
		{"malformed-tracked-url", "/example/widget/pull/5943", 5943},
		{"misleading-query", evidenceURL + "?next=/pull/7", 7},
		{"misleading-fragment", evidenceURL + "#/pull/7", 7},
		{"misleading-raw-number", evidenceURL + "?ref=/pull/7", 5943},
		{"tracked-repo-mismatch", "https://github.com/Example/widget/pull/5943", 5943},
		{"nonpositive-number", "https://github.com/example/widget/pull/0", 0},
		{"different-number", evidenceURL, 7},
		{"missing-url", "", 5943},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVouchEvidenceFixture()
			f.number, f.run.PullRequestURL = tc.number, &tc.url
			if tc.url == "" {
				f.run.PullRequestURL = nil
			}
			f.seed(t, "slices_integrated", f.wave())
			f.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": tc.url})
			f.reject(t, vouchInvalidPR, "")
		})
	}
}

func testVouchEvidenceRows(t *testing.T) {
	for _, category := range []string{"slices_integrated", "integration_commit_recorded", "consolidated_pr_opened", "branch_rebased", "pull_request_opened"} {
		t.Run(category, func(t *testing.T) {
			for _, name := range []string{"audit-error", "nil-entry", "wrong-category", "missing-run", "wrong-run", "zero-sequence",
				"malformed-json", "null-payload", "missing-actor", "user-actor", "agent-actor"} {
				if strings.HasSuffix(name, "-actor") && (category == "pull_request_opened" || (category == CategoryBranchRebased && name == "user-actor")) {
					continue // any ordinary opening vetoes, and user rebases are valid
				}
				t.Run(name, func(t *testing.T) {
					f := newVouchEvidenceFixture()
					f.seed(t, "slices_integrated", f.wave())
					p := map[string]map[string]any{
						"slices_integrated": f.wave(), "integration_commit_recorded": f.fold(),
						"consolidated_pr_opened": {"pull_request_url": evidenceURL},
						"branch_rebased":         f.rebase(), "pull_request_opened": {"head_sha": evidenceMerge},
					}[category]
					f.seed(t, category, p)
					want := vouchBadEntry
					switch name {
					case "audit-error":
						want = vouchEvidenceRead
					case "malformed-json", "null-payload":
						want = vouchBadPayload
					case "missing-actor", "user-actor", "agent-actor":
						want = vouchBadActor
					}
					f.audit.onRead = func(id uuid.UUID, cat string, rows []*audit.Entry) ([]*audit.Entry, error) {
						if id != f.run.ID || cat != category {
							return rows, nil
						}
						last := len(rows) - 1
						bad := *rows[last]
						rows[last] = &bad
						switch name {
						case "audit-error":
							return rows, errors.New("partial audit read")
						case "nil-entry":
							rows[last] = nil
						case "wrong-category":
							bad.Category = "fixup_pushed"
						case "missing-run":
							bad.RunID = nil
						case "wrong-run":
							bad.RunID = &f.child.ID
						case "zero-sequence":
							bad.Sequence = 0
						case "malformed-json":
							bad.Payload = json.RawMessage(`{"bad"`)
						case "null-payload":
							bad.Payload = json.RawMessage("null")
						case "missing-actor":
							bad.ActorKind = nil
						case "user-actor":
							actor := audit.ActorUser
							bad.ActorKind = &actor
						case "agent-actor":
							actor := audit.ActorAgent
							bad.ActorKind = &actor
						}
						return rows, nil
					}
					f.reject(t, want, category)
				})
			}
		})
	}
}

// Each bad row has a complete neighbor on the same parent. Silently ignoring
// malformed evidence would select that neighbor's base in either order.
func testVouchEvidencePayloads(t *testing.T) {
	type change struct {
		name, kind, key string
		value           any
	}
	cases := []change{
		{"missing-branch", "wave", "consolidated_branch", nil},
		{"wrong-branch", "slice", "consolidated_branch", "other"},
		{"head-case", "fold", "consolidated_branch", "upper"},
		{"missing-merge", "slice", "merge_sha", nil},
		{"malformed-merge", "slice", "merge_sha", strings.Repeat("X", 40)},
		{"malformed-wave-sha", "wave", "integration_commit_shas", []string{evidenceMerge, "abc"}},
		{"wrong-width-wave-sha", "wave", "integration_commit_shas", []string{evidenceMerge, strings.Repeat("b", 64)}},
		{"slice-claims-base", "slice", "base_ref", evidenceBase},
		{"slice-claims-sha", "slice", "base_sha", evidenceTip},
		{"unknown-kind", "fold", "kind", "other"},
		{"malformed-fold", "fold", "merge_sha", "abc"},
		{"missing-base-ref", "wave", "base_ref", nil},
		{"missing-base-sha", "wave", "base_sha", nil},
		{"short-base-sha", "wave", "base_sha", "abc"},
		{"wrong-width-base-sha", "wave", "base_sha", strings.Repeat("b", 64)},
		{"conflicting-waves", "wave", "base_ref", "release/y"},
		{"conflicting-fold", "fold", "base_ref", "release/y"},
		{"conflicting-case", "wave", "base_ref", "release/X"},
		{"older-conflict", "wave", "base_ref", "release/old"},
		{"negative-index", "slice", "slice_index", -1},
		{"bad-child", "slice", "child_run_id", "10000000-0000-0000-0000-00000000000z"},
		{"wave-kind", "wave", "kind", "other"},
		{"null-slice-kind", "slice", "kind", json.RawMessage("null")},
		{"empty-slice-kind", "slice", "kind", ""},
		{"null-slice-base", "slice", "base_ref", json.RawMessage("null")},
		{"nil-child", "slice", "child_run_id", uuid.Nil.String()},
		{"bad-wave-child", "wave", "child_run_ids", []string{"bad"}},
		{"empty-wave", "wave", "child_run_ids", []string{}},
		{"wrong-count", "wave", "slice_count", 2},
		{"fold-with-child", "fold", "child_run_id", uuid.New().String()},
		{"fold-with-index", "fold", "slice_index", 0},
		{"opening-missing-url", "opening", "pull_request_url", nil},
		{"opening-url-mismatch", "opening", "pull_request_url", "https://github.com/other/widget/pull/5943"},
		{"opening-wrong-number", "opening", "pull_request_url", "https://github.com/example/widget/pull/7"},
		{"rebase-wrong-run", "rebase", "run_id", uuid.New().String()},
		{"rebase-wrong-number", "rebase", "pr_number", 7},
		{"rebase-wrong-branch", "rebase", "branch", "other"},
		{"rebase-missing-base", "rebase", "base_ref", nil},
		{"rebase-disagrees", "rebase", "base_ref", "release/X"},
	}
	for kind, fields := range map[string][]string{
		"slice":   {"consolidated_branch", "merge_sha", "slice_index", "child_run_id"},
		"fold":    {"consolidated_branch", "merge_sha", "kind", "base_ref", "base_sha"},
		"wave":    {"consolidated_branch", "integration_commit_shas", "child_run_ids", "slice_count", "base_ref", "base_sha"},
		"opening": {"pull_request_url"}, "rebase": {"run_id", "pr_number", "branch", "base_ref"},
	} {
		for _, key := range fields {
			for label, value := range map[string]any{"absent": nil, "null": json.RawMessage("null"), "empty": "", "wrong-type": true} {
				cases = append(cases, change{kind + "-" + key + "-" + label, kind, key, value})
			}
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, first := range []bool{false, true} {
				f := newVouchEvidenceFixture()
				want, cat, p := vouchBadIntegration, "integration_commit_recorded", f.slice()
				switch tc.kind {
				case "fold":
					p = f.fold()
				case "wave":
					cat, p = "slices_integrated", f.wave()
				case "opening":
					want, cat, p = vouchOpeningMismatch, "consolidated_pr_opened", map[string]any{"pull_request_url": evidenceURL}
				case "rebase":
					want, cat, p = vouchRebaseMismatch, CategoryBranchRebased, f.rebase()
				}
				if tc.key == "base_ref" && (tc.kind == "fold" || tc.kind == "wave") {
					want = vouchBadBaseRef
					if strings.Contains(tc.name, "conflict") {
						want = vouchConflictingBase
					}
				}
				p[tc.key] = tc.value
				switch {
				case tc.value == nil:
					delete(p, tc.key)
				case tc.name == "head-case":
					p[tc.key] = strings.ToUpper(f.head)
				case tc.name == "empty-wave":
					p["slice_count"] = 0
				}
				if first {
					f.seed(t, cat, p)
				}
				f.seed(t, "slices_integrated", f.wave())
				if !first {
					f.seed(t, cat, p)
				}
				f.reject(t, want, cat)
			}
		})
	}
}
