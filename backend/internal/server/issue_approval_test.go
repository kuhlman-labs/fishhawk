package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/role"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// Tests the slash-command approval flow end-to-end through the
// Server.HandleApprovalCommand path (#238). Uses real-ish fakes
// for the run, approval, audit, stagecheck, and orchestrator
// repos; swaps in a recording GitHub commenter so reply text can
// be asserted on.

func TestHandleApprovalCommand_PlanApprove_PostsSlashReplyAndStatus(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		ApprovalRepo: ar,
		AuditRepo:    au,
		Orchestrator: o,
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        rr,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded", stage.State)
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval not recorded: %+v", ar.all)
	}
	if ar.all[0].Surface != approval.SurfaceGitHubComment {
		t.Errorf("approval.Surface = %q, want github_comment", ar.all[0].Surface)
	}
	if ar.all[0].ApproverSubject != "alice" {
		t.Errorf("approver = %q, want alice", ar.all[0].ApproverSubject)
	}

	// Two comments expected: the per-sender slash reply
	// (#377 unsuppressed it once the redundant broadcast went away)
	// plus the sticky-status seed (E20.4 / #330). The slash reply
	// names the approver + the stage + the run id so the actor
	// gets a typed-command confirmation; the status comment carries
	// the live run state for everyone else watching.
	got := gh.calls()
	if len(got) != 2 {
		t.Fatalf("expected 2 comments (slash reply + status); got %d bodies %v", len(got), commentBodies(got))
	}
	var reply, status string
	for _, c := range got {
		if strings.HasPrefix(c.body, "Approved by ") {
			reply = c.body
		} else if strings.Contains(c.body, "Fishhawk run") {
			status = c.body
		}
	}
	if reply == "" {
		t.Fatalf("expected a slash success reply; got bodies %v", commentBodies(got))
	}
	if status == "" {
		t.Fatalf("expected a sticky-status comment; got bodies %v", commentBodies(got))
	}
	if !strings.Contains(reply, "@alice") {
		t.Errorf("slash reply should mention approver: %q", reply)
	}
	// Regression guard for #305: the @login must not be backticked.
	if strings.Contains(reply, "`@") {
		t.Errorf("slash reply must not backtick-wrap the @mention: %q", reply)
	}
}

func TestHandleApprovalCommand_Reject_FailsStageAndReplies(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:7"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// Plan stage — review-stage rejects are refused on the slash path
	// per ADR-018 / #313 (covered by TestHandleApprovalCommand_ReviewStage_RejectAlsoRefused).
	// This test pins the reject end-to-end for plan stages.
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	// No ArtifactRepo: a reject never reaches the #5392 exclusivity refusal
	// (approve-only), and a wired plan would change the plan-comment render
	// this test's reply ordering reads.
	s := New(Config{
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ApprovalRepo: ar,
		AuditRepo:    au,
		Orchestrator: o,
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    7,
		InstallationID: 99,
		SenderLogin:    "bob",
		Decision:       webhook.MatchActionReject,
		Comment:        "scope is too wide",
	}); err != nil {
		t.Fatal(err)
	}
	if stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", stage.State)
	}
	if got := ar.all[0].Decision; got != approval.DecisionReject {
		t.Errorf("decision = %q", got)
	}
	if got := ar.all[0].Comment; got == nil || *got != "scope is too wide" {
		t.Errorf("comment = %v, want 'scope is too wide'", got)
	}
	if !strings.Contains(gh.calls()[0].body, "Rejected") {
		t.Errorf("reply should say Rejected: %q", gh.calls()[0].body)
	}
}

// TestHandleApprovalCommand_PlanReject_StillPostsSlashReply locks in
// the contract from #304: the plan-approve case is the only path that
// suppresses the slash reply. A plan-stage reject has no companion
// broadcast (NotifyPlanApproved only fires on approve), so the slash
// reply remains the sole confirmation on the issue thread.
func TestHandleApprovalCommand_PlanReject_StillPostsSlashReply(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionReject,
	}); err != nil {
		t.Fatal(err)
	}
	if stage.State != run.StageStateFailed {
		t.Errorf("stage state = %q, want failed", stage.State)
	}
	// Two comments expected: the slash reply on plan-reject (the
	// only path that doesn't suppress it in favor of a broadcast)
	// and the sticky-status update (E20.4 / #330).
	got := gh.calls()
	var reply, status string
	for _, c := range got {
		switch {
		case strings.HasPrefix(c.body, "Rejected by "):
			reply = c.body
		case strings.Contains(c.body, "Fishhawk run"):
			status = c.body
		}
	}
	if reply == "" {
		t.Fatalf("expected a 'Rejected by ' slash reply; got bodies %v", commentBodies(got))
	}
	if status == "" {
		t.Fatalf("expected a sticky-status comment; got bodies %v", commentBodies(got))
	}
}

func TestHandleApprovalCommand_ReviewStage_PostsHelpReply(t *testing.T) {
	// ADR-018 / #313: review-stage approval moved to GitHub.
	// `/fishhawk approve` against a review stage replies with a
	// help message that names the PR; no approval row written,
	// no stage transition.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	prURL := "https://github.com/x/y/pull/42"
	r.PullRequestURL = &prURL

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypeReview

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatal(err)
	}

	// No approval recorded — the prune runs before submit.
	if len(ar.all) != 0 {
		t.Errorf("approval should not be recorded; got %+v", ar.all)
	}
	// Stage stays awaiting_approval.
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", stage.State)
	}
	// Help reply posted with the PR URL.
	calls := gh.calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 reply; got %d", len(calls))
	}
	body := calls[0].body
	if !strings.Contains(body, "Review-stage approval is recorded from GitHub's PR surface") {
		t.Errorf("reply body should explain the GitHub-side move: %q", body)
	}
	if !strings.Contains(body, prURL) {
		t.Errorf("reply body should include PR URL: %q", body)
	}
}

func TestHandleApprovalCommand_ReviewStage_RejectAlsoRefused(t *testing.T) {
	// Reject command targeting a review stage gets the same help
	// reply. The surface is gone, not the verb.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypeReview

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au, ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionReject,
	}); err != nil {
		t.Fatal(err)
	}
	if len(ar.all) != 0 {
		t.Errorf("approval should not be recorded; got %+v", ar.all)
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval", stage.State)
	}
	body := gh.calls()[0].body
	if !strings.Contains(body, "Review-stage approval is recorded from GitHub's PR surface") {
		t.Errorf("reject reply should also explain the move: %q", body)
	}
}

func TestHandleApprovalCommand_NoAwaitingStage_RepliesAndSkips(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:1"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"

	// Stage is in pending — not awaiting approval.
	rr.seedStage(r.ID, 0, run.StageStatePending)

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 1, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatal(err)
	}
	if len(ar.all) != 0 {
		t.Errorf("approval should not be recorded; got %+v", ar.all)
	}
	if !strings.Contains(gh.calls()[0].body, "No stage on this issue's run is awaiting approval") {
		t.Errorf("reply should explain no awaiting stage: %q", gh.calls()[0].body)
	}
}

// TestHandleApprovalCommand_ApproveSucceedsRegardlessOfCheckState
// pins the post-#253 (ADR-017) contract for the slash-command
// approval path: a failing blocking check no longer refuses approve.
// Reviewers approve based on plan + diff; GitHub branch protection
// blocks the merge until the required checks report green.
func TestHandleApprovalCommand_ApproveSucceedsRegardlessOfCheckState(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:9"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	// Plan stage — review-stage slash approvals are refused per
	// ADR-018 / #313. This test pins the ADR-017 "approve despite
	// failing check" contract for the plan-stage path; the
	// review-stage equivalent moved to GitHub's PR surface.
	stage.Type = run.StageTypePlan
	stage.Gate = &run.Gate{
		Kind: run.GateKindApproval,
	}

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	scs := newFakeStageCheckRepo()
	// A failing observed check used to refuse the slash approval; it
	// no longer does. Seeded to prove the dropped gate.
	scs.seed(stage.ID, "ci_pass", stagecheck.StateFail)
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		StageCheckRepo: scs, Orchestrator: o,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 9, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatal(err)
	}
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage should advance to succeeded; got %q", stage.State)
	}
	if len(ar.all) != 1 {
		t.Errorf("approval should be recorded; got %+v", ar.all)
	}
	body := gh.calls()[0].body
	if strings.Contains(body, "blocking checks have not passed") {
		t.Errorf("reply should not reference dropped gate wording: %q", body)
	}
}

func TestHandleApprovalCommand_RepeatAfterAdvance_RepliesNoAwaitingStage(t *testing.T) {
	// Once an approve transitions the stage to succeeded, a second
	// approve from the same reviewer on the same issue can't find
	// an awaiting-approval stage — the run has moved on. The reply
	// should explain that, not falsely claim success.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	params := webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}
	if err := s.HandleApprovalCommand(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if err := s.HandleApprovalCommand(context.Background(), params); err != nil {
		t.Fatal(err)
	}

	if len(ar.all) != 1 {
		t.Errorf("approval repo should have one row; got %d", len(ar.all))
	}
	// Three comments expected: the first attempt's plan-approved
	// broadcast (#274), the first attempt's sticky-status seed
	// (E20.4 / #330), and the second attempt's "no awaiting stage"
	// slash reply. The slash reply on the plan-approve path is
	// suppressed in favor of the broadcast (#304), so the first
	// attempt posts the broadcast + status; the second never
	// reaches the status hook because it returns early on the
	// missing-awaiting-stage branch.
	calls := gh.calls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 comments (broadcast + status seed + 2nd-attempt reply); got %d: %v", len(calls), commentBodies(calls))
	}
	var noAwaitingReply string
	for _, c := range calls {
		if strings.Contains(c.body, "No stage on this issue's run is awaiting approval") {
			noAwaitingReply = c.body
		}
	}
	if noAwaitingReply == "" {
		t.Errorf("expected one comment explaining 'no awaiting stage'; got bodies %v", commentBodies(calls))
	}
}

func TestHandleApprovalCommand_NoNotifier_NoOpReply(t *testing.T) {
	// Without an issueNotifier wired, the slash-command handler
	// short-circuits at approvalCommandConfigured() and logs.
	// No reply, no approval written.
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	_ = stage
	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		// No ExternalURL → no issueNotifier.
	})
	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatal(err)
	}
	if len(ar.all) != 0 {
		t.Errorf("approval should not be recorded without notifier; got %+v", ar.all)
	}
}

func TestHandleApprovalCommand_RepoLookupFailure_RepliesGracefully(t *testing.T) {
	rr := &orchestratorRepoFailingList{listErr: errors.New("db down")}
	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatal(err)
	}
	if got := gh.calls(); len(got) != 1 || !strings.Contains(got[0].body, "Could not look up the run") {
		t.Errorf("expected look-up-failed reply; got %+v", got)
	}
}

// --- reply-comment approval (E17.3 / #338) ---

// TestHandleApprovalCommand_ReplyComment_NoAwaitingStage_SkipsSilently
// locks in the core E17.3 contract: when source is ReplyComment, an
// "issue has no awaiting-approval plan stage" condition does NOT
// produce an unsolicited reply. The operator's "+1" might have been
// agreeing with another comment unrelated to Fishhawk.
func TestHandleApprovalCommand_ReplyComment_NoAwaitingStage_SkipsSilently(t *testing.T) {
	rr := newOrchestratorRepo()
	// No run for this issue — findAwaitingApprovalStage returns
	// found=false.
	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         webhook.ApprovalSourceReplyComment,
	}); err != nil {
		t.Fatal(err)
	}
	if got := gh.calls(); len(got) != 0 {
		t.Errorf("reply-comment with no awaiting stage should produce no reply; got %d: %v",
			len(got), commentBodies(got))
	}
	if len(ar.all) != 0 {
		t.Errorf("no approval row should be written; got %+v", ar.all)
	}
}

// TestHandleApprovalCommand_ReplyComment_ReviewStage_SkipsSilently
// covers the second silent-skip branch: when the awaiting stage is
// a review (not plan), the reply-comment path skips rather than
// posting the review-stage help reply. ADR-018 owns the review
// approval surface; a generic "+1" on the issue thread isn't
// scoped to that.
func TestHandleApprovalCommand_ReplyComment_ReviewStage_SkipsSilently(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	prURL := "https://github.com/x/y/pull/42"
	r.PullRequestURL = &prURL

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypeReview

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
		Source:   webhook.ApprovalSourceReplyComment,
	}); err != nil {
		t.Fatal(err)
	}
	if got := gh.calls(); len(got) != 0 {
		t.Errorf("reply-comment on review stage should produce no reply; got %d: %v",
			len(got), commentBodies(got))
	}
	if len(ar.all) != 0 {
		t.Errorf("no approval row should be written; got %+v", ar.all)
	}
}

// TestHandleApprovalCommand_SlashCommand_NoAwaitingStage_StillReplies
// is the inverse regression: the silent-skip behavior is gated on
// Source=ReplyComment, NOT a behavior change for the slash path.
// Slash commands keep their explicit help replies.
func TestHandleApprovalCommand_SlashCommand_NoAwaitingStage_StillReplies(t *testing.T) {
	rr := newOrchestratorRepo()
	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
		Source:   webhook.ApprovalSourceSlash, // explicit slash → loud reply
	}); err != nil {
		t.Fatal(err)
	}
	got := gh.calls()
	if len(got) != 1 {
		t.Fatalf("slash path should still post an explicit reply; got %d", len(got))
	}
	if !strings.Contains(got[0].body, "No stage on this issue's run is awaiting approval") {
		t.Errorf("reply should explain no-awaiting-stage: %q", got[0].body)
	}
}

// TestHandleApprovalCommand_ReplyComment_HappyPath covers the
// E17.4 / #339 happy path end-to-end: an authorized reviewer types
// "+1" → the matcher (E17.3) routes Source=reply_comment →
// HandleApprovalCommand writes the approval with
// SurfaceGitHubReplyComment, advances the stage, and posts NO
// inline slash reply because the typed `+1` is the user's
// confirmation. After #377, no plan-approved broadcast is posted
// either — the plan-comment edit (when a plan comment exists)
// carries the new approval state in its footer; the sticky-status
// comment surfaces it in the activity feed. In this fixture no
// plan artifact is seeded, so the plan-comment refire silent-skips
// and only the sticky-status seed comment fires.
func TestHandleApprovalCommand_ReplyComment_HappyPath(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		ApprovalRepo: ar,
		AuditRepo:    au,
		Orchestrator: o,
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
		Source:   webhook.ApprovalSourceReplyComment,
	}); err != nil {
		t.Fatal(err)
	}

	// Stage transitioned.
	if stage.State != run.StageStateSucceeded {
		t.Errorf("stage state = %q, want succeeded", stage.State)
	}

	// Approval row carries the new Surface value.
	if len(ar.all) != 1 {
		t.Fatalf("expected 1 approval row; got %d", len(ar.all))
	}
	got := ar.all[0]
	if got.Surface != approval.SurfaceGitHubReplyComment {
		t.Errorf("Surface = %q, want %q", got.Surface, approval.SurfaceGitHubReplyComment)
	}
	if got.ApproverSubject != "alice" {
		t.Errorf("approver = %q, want alice", got.ApproverSubject)
	}
	if got.Decision != approval.DecisionApprove {
		t.Errorf("decision = %q", got.Decision)
	}

	// Only the sticky-status seed fires here: the per-call slash
	// reply is suppressed on the reply path (would echo "Approved"
	// back at a "+1"), the plan-approved broadcast was retired
	// (#377), and no plan artifact is seeded so the plan-comment
	// refire silent-skips.
	calls := gh.calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 comment (sticky status only); got %d bodies %v", len(calls), commentBodies(calls))
	}
	if !strings.Contains(calls[0].body, "Fishhawk run") {
		t.Errorf("expected sticky-status comment; got %q", calls[0].body)
	}
	for _, c := range calls {
		if strings.HasPrefix(c.body, "Approved by ") {
			t.Errorf("reply-comment path should not echo a per-call success reply: %q", c.body)
		}
	}
}

// TestHandleApprovalCommand_ReplyComment_NonApprover_SkipsSilently
// finishes the silent-skip contract from E17.3: a "+1" from a user
// not in the gate's approver list is dropped without a reply.
func TestHandleApprovalCommand_ReplyComment_NonApprover_SkipsSilently(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	r.WorkflowID = "feature_change"
	// Workflow spec restricts plan-stage approvers to the tech_lead
	// role; the stub team lister returns no members for that team,
	// so any subject (including "passerby") fails the role check.
	r.WorkflowSpec = []byte(`version: "0.3"
roles:
  tech_lead:
    members: ["@org/tech-leads"]
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        inputs:
          - source: github_issue
            required: true
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
      - id: implement
        type: implement
        executor:
          agent: claude-code
`)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	resolver := role.NewResolver(&stubTeamLister{teamMembers: nil})

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		RoleResolver: resolver,
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "passerby", // not in any role
		Decision:    webhook.MatchActionApprove,
		Source:      webhook.ApprovalSourceReplyComment,
	}); err != nil {
		t.Fatal(err)
	}

	if len(ar.all) != 0 {
		t.Errorf("no approval row should be written for non-approver; got %+v", ar.all)
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state advanced unexpectedly: %q", stage.State)
	}
	if calls := gh.calls(); len(calls) != 0 {
		t.Errorf("non-approver reply should not produce any GitHub comment; got %d: %v",
			len(calls), commentBodies(calls))
	}
	// The legacy v0/v1 approvers deny stays UNAUDITED (ADR-123 D4 / #4755
	// audits only a channel refusal): no approval_comment_refused entry.
	if n := len(refusalEntries(t, au)); n != 0 {
		t.Errorf("approval_comment_refused entries = %d, want 0 — the legacy deny is not a channel refusal", n)
	}
}

// TestHandleApprovalCommand_ReplyComment_DuplicateIdempotent locks in
// the idempotency guarantee. A second "+1" from the same reviewer
// finds the existing approval row (dedup on (stage_id, subject)) and
// silently no-ops on the reply path.
func TestHandleApprovalCommand_ReplyComment_DuplicateIdempotent(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	params := webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
		Source:   webhook.ApprovalSourceReplyComment,
	}
	// Two "+1" replies from alice — the second is a re-fire after
	// the first stage transition has already settled.
	if err := s.HandleApprovalCommand(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if err := s.HandleApprovalCommand(context.Background(), params); err != nil {
		t.Fatal(err)
	}

	if len(ar.all) != 1 {
		t.Errorf("approval row should be deduped to 1; got %d", len(ar.all))
	}
	// Body scan: only the first attempt's broadcast + sticky status
	// fire. The second attempt finds no awaiting stage (it
	// transitioned on the first call) and silent-skips.
	calls := gh.calls()
	for _, c := range calls {
		if strings.HasPrefix(c.body, "Approved by ") {
			t.Errorf("reply-comment duplicate must not echo a success reply: %q", c.body)
		}
		if strings.Contains(c.body, "already submitted") {
			t.Errorf("reply-comment duplicate must not surface the 'prior decision' reply: %q", c.body)
		}
	}
}

// --- cross-forge identity conflation (E45.19 / #2036) ---

// gitLabNoteEvent builds a webhook.Event shaped like a GitLab note on
// an Issue with the given body, carrying the source-forge + credential
// discriminator ParseGitLabEvent stamps. Drives the real dispatcher
// classifier (MatchGitLabEvent → matchGitLabNote) rather than a
// hand-built Match.
func gitLabNoteEvent(repo, credRef, sender, noteBody string, issueIID int) webhook.Event {
	raw := fmt.Sprintf(`{"object_attributes":{"note":%q,"noteable_type":"Issue"},"issue":{"iid":%d}}`, noteBody, issueIID)
	return webhook.Event{
		Type:          "note",
		Forge:         webhook.ForgeGitLab,
		CredentialRef: credRef,
		Sender:        sender,
		Repo:          repo,
		RawBody:       []byte(raw),
	}
}

// TestGitLabApproval_CrossForge_DoesNotAdvanceCollidingGitHubRun is the
// binding-condition-1 continuous cross-boundary test: a GitLab-sourced
// approval note flows through the REAL webhook.Dispatcher path
// (Dispatcher.Handle → handleApprovalCommand) into
// server.HandleApprovalCommand, and MUST NOT act on a seeded GitHub run
// whose (Repo, issue:N) collide. The GitHub run's stage is left
// untouched (no ApprovalRepo.Submit, state unchanged); the slash
// variant fires the loud no-awaiting-stage reply resolved to the GitLab
// credential scope, the reply-comment variant skips silently. This is
// the seam the whole fix defends, exercised end-to-end in one test.
func TestGitLabApproval_CrossForge_DoesNotAdvanceCollidingGitHubRun(t *testing.T) {
	cases := []struct {
		name        string
		noteBody    string // slash → loud; "+1" → reply-comment silent
		wantReplies int
	}{
		{"slash approval fires loud no-awaiting reply", "/fishhawk approve", 1},
		{"reply-comment approval skips silently", "+1", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := newOrchestratorRepo()
			// Seed a GitHub run whose Repo string + issue number
			// string-collide with the GitLab project path + note iid.
			r := rr.seedRun()
			r.TriggerSource = run.TriggerGitHubIssue
			triggerRef := "issue:42"
			r.TriggerRef = &triggerRef
			r.InstallationID = ptrInt64(99)
			r.Repo = "gitlab-org/gitlab-test"

			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			stage.Type = run.StageTypePlan

			ar := newFakeApprovalRepo()
			au := newAuditCompleteAuditFake()
			gh := newSlashGitHubRecorder()
			o := &orchestrator.Orchestrator{Runs: rr}

			s := New(Config{
				ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
				Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
				Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
			})
			s.issueNotifier = issuecomment.New(issuecomment.Deps{
				GitHub: gh, Runs: rr, Audit: au,
				ExternalURL: "https://app.fishhawk.example.com",
			})

			// Drive the REAL dispatcher with the server as its
			// approval handler — one continuous path, no shortcut.
			d := &webhook.Dispatcher{ApprovalHandler: s}
			ev := gitLabNoteEvent("gitlab-org/gitlab-test", "gitlab:5", "root", tc.noteBody, 42)
			if err := d.Handle(context.Background(), ev); err != nil {
				t.Fatalf("Dispatcher.Handle: %v", err)
			}

			// The colliding GitHub run is untouched.
			if len(ar.all) != 0 {
				t.Errorf("GitHub run must not be advanced by a GitLab approval; got approvals %+v", ar.all)
			}
			if stage.State != run.StageStateAwaitingApproval {
				t.Errorf("GitHub stage state = %q, want awaiting_approval (unchanged)", stage.State)
			}

			calls := gh.calls()
			if len(calls) != tc.wantReplies {
				t.Fatalf("want %d replies; got %d: %v", tc.wantReplies, len(calls), commentBodies(calls))
			}
			if tc.wantReplies == 1 {
				if !strings.Contains(calls[0].body, "No stage on this issue's run is awaiting approval") {
					t.Errorf("slash reply should be the no-awaiting-stage help: %q", calls[0].body)
				}
				// Reply scope resolves from the GitLab CredentialRef
				// (forge.FromRef), NOT the GitHub installation wrapper.
				if got, want := calls[0].scope, forge.FromRef("gitlab:5"); got != want {
					t.Errorf("reply scope = %+v, want FromRef(gitlab:5) %+v", got, want)
				}
			}
		})
	}
}

// TestNamespacedApproverSubject pins the subject-namespacing helper:
// GitHub (empty / "github" forge) keeps the bare login so the existing
// path is unchanged; any other forge prefixes with the forge id so a
// GitLab username cannot string-collide with a bare GitHub login.
func TestNamespacedApproverSubject(t *testing.T) {
	cases := []struct {
		name  string
		forge string
		login string
		want  string
	}{
		{"empty forge is bare GitHub login", "", "alice", "alice"},
		{"explicit github is bare login", "github", "alice", "alice"},
		{"gitlab is namespaced", "gitlab", "alice", "gitlab:alice"},
		{"gitlab distinct from colliding github login", webhook.ForgeGitLab, "root", "gitlab:root"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := namespacedApproverSubject(tc.forge, tc.login); got != tc.want {
				t.Errorf("namespacedApproverSubject(%q, %q) = %q, want %q", tc.forge, tc.login, got, tc.want)
			}
		})
	}
}

// TestHandleApprovalCommand_GitHubPreservation is the binding-condition-2
// regression: for a GitHub approval event (empty Forge / CredentialRef,
// as the dispatcher forwards) the reply notifier scope stays
// InstallationID-derived (forge.FromGitHubInstallationID, NOT FromRef)
// and the persisted ApproverSubject / audit ActorSubject stay the bare
// login. A regression that GitLab-shaped the GitHub path fails here.
func TestHandleApprovalCommand_GitHubPreservation(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}

	s := New(Config{
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
		Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: rr, Audit: au,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99, SenderLogin: "alice",
		Decision: webhook.MatchActionApprove,
		Source:   webhook.ApprovalSourceSlash,
		// Forge + CredentialRef deliberately empty — the GitHub shape.
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	// Persisted approver stays the bare login (no forge namespace).
	if len(ar.all) != 1 {
		t.Fatalf("expected 1 approval row; got %d", len(ar.all))
	}
	if ar.all[0].ApproverSubject != "alice" {
		t.Errorf("ApproverSubject = %q, want bare login alice", ar.all[0].ApproverSubject)
	}

	// Audit ActorSubject stays the bare login.
	var found bool
	for _, e := range au.entries {
		if e.Category == "approval_submitted" {
			found = true
			if e.ActorSubject == nil || *e.ActorSubject != "alice" {
				t.Errorf("audit ActorSubject = %v, want bare login alice", e.ActorSubject)
			}
		}
	}
	if !found {
		t.Errorf("expected an approval_submitted audit entry")
	}

	// The slash success reply resolves to the GitHub installation
	// scope, NOT a forge ref.
	var replyScopeSeen forge.CredentialScope
	var sawReply bool
	for _, c := range gh.calls() {
		if strings.HasPrefix(c.body, "Approved by ") {
			sawReply = true
			replyScopeSeen = c.scope
		}
	}
	if !sawReply {
		t.Fatalf("expected an 'Approved by' slash reply; got bodies %v", commentBodies(gh.calls()))
	}
	if want := forge.FromGitHubInstallationID(99); replyScopeSeen != want {
		t.Errorf("reply scope = %+v, want FromGitHubInstallationID(99) %+v", replyScopeSeen, want)
	}
}

// --- helpers ---

// legacyCommentGateSpec is a PARSEABLE workflow-v0 spec whose plan stage
// declares NO approval gate, so fetchGateForStage returns the legacy
// no-approvers context and a comment approval from any sender is admitted
// (ADR-123 D4 / #4755 keeps that v0/v1 outcome). A v0 approval gate must carry
// `approvers`, so "no approvers" is modelled by omitting the gate.
const legacyCommentGateSpec = `version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: claude-code
`

// legacyCommentGate puts r on the legacy v0 no-approvers gate above. Since
// ADR-123 D4 (#4755) the comment channel refuses a run with no readable cached
// spec, so every comment-approval test that must reach Submit seeds one.
func legacyCommentGate(r *run.Run) {
	r.WorkflowID = "feature_change"
	r.WorkflowSpec = []byte(legacyCommentGateSpec)
}

// legacyCommentResolver is the RoleResolver a legacy-gate comment-approval test
// wires: the channel refuses a v0/v1 gate when none is configured (ADR-123 D4 /
// #4755). Its team lister lists nobody, which the no-approvers gate never asks.
func legacyCommentResolver() *role.Resolver {
	return role.NewResolver(&stubTeamLister{})
}

// splitBroadcastAndStatus picks the plan-approved broadcast (the
// "Plan approved by" comment) and the sticky-status comment (the
// "Fishhawk run" header) out of a recorded call list. Returns the
// matched bodies, or empty strings when not found.
func splitBroadcastAndStatus(calls []slashCommentCall) (broadcast, status string) {
	for _, c := range calls {
		switch {
		case strings.Contains(c.body, "Plan approved by"):
			broadcast = c.body
		case strings.Contains(c.body, "Fishhawk run"):
			status = c.body
		}
	}
	return broadcast, status
}

// commentBodies returns just the body slice for diagnostics in
// failed assertions.
func commentBodies(calls []slashCommentCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.body)
	}
	return out
}

type slashCommentCall struct {
	repo        string
	issueNumber int
	body        string
	scope       forge.CredentialScope
}

type slashGitHubRecorder struct {
	mu     sync.Mutex
	stored []slashCommentCall
}

func newSlashGitHubRecorder() *slashGitHubRecorder { return &slashGitHubRecorder{} }

func (g *slashGitHubRecorder) calls() []slashCommentCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]slashCommentCall, len(g.stored))
	copy(out, g.stored)
	return out
}

// CreateIssueComment satisfies issuecomment.IssueCommenter.
func (g *slashGitHubRecorder) CreateIssueComment(_ context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, issueNumber int, body string) (*githubclient.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stored = append(g.stored, slashCommentCall{repo: repo.String(), issueNumber: issueNumber, body: body, scope: scope})
	return &githubclient.IssueComment{ID: int64(len(g.stored)), Body: body}, nil
}

// UpdateIssueComment satisfies the IssueCommenter interface
// extended in #328. Slash-approval tests don't exercise the
// update path; returning a happy response keeps the interface
// satisfied.
func (g *slashGitHubRecorder) UpdateIssueComment(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, commentID int64, body string) (*githubclient.IssueComment, error) {
	return &githubclient.IssueComment{ID: commentID, Body: body}, nil
}

// CreateReview is a no-op stub for the IssueCommenter interface extension
// landed in #1785 (advisory COMMENT-type PR reviews). Slash-approval tests
// don't exercise the PR-review path; a happy response keeps the interface
// satisfied.
func (g *slashGitHubRecorder) CreateReview(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _ int, _ githubclient.CreateReviewParams) (*githubclient.CreateReviewResult, error) {
	return &githubclient.CreateReviewResult{}, nil
}

func (g *slashGitHubRecorder) ListIssueComments(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _ int) ([]githubclient.FetchedIssueComment, error) {
	return nil, nil
}

// orchestratorRepoFailingList wraps orchestratorRepo to inject a
// failing ListRuns. The other methods come through the embedded
// pointer; the test only exercises the look-up path so anything
// past the ListRuns failure is unreachable.
type orchestratorRepoFailingList struct {
	*orchestratorRepo
	listErr error
}

func (r *orchestratorRepoFailingList) ListRuns(_ context.Context, _ run.ListRunsFilter) ([]*run.Run, error) {
	return nil, r.listErr
}

// slashApprovalFixture stands up the run/stage/repos/notifier a slash-command
// approval test needs, returning the server, the approval repo (to read
// committed state), the GitHub recorder (to read reply text), and the chained
// audit fake (to read recorded audit entries, E67.24 / #2621). Mirrors
// TestHandleApprovalCommand_PlanApprove_PostsSlashReplyAndStatus's setup.
func slashApprovalFixture(t *testing.T) (*Server, *fakeApprovalRepo, *slashGitHubRecorder, *auditCompleteAuditFake) {
	t.Helper()
	s, ar, gh, au, _, _ := slashApprovalFixtureWithStage(t)
	return s, ar, gh, au
}

// slashApprovalFixtureWithStage is slashApprovalFixture that also returns the
// awaiting plan stage and the wired artifact store (#5392), so a test can seed
// the plan under approval or swap the store. The store is a
// gatedPlanArtifactRepo: an artifact-less plan stage reads back the
// synthesized minimal plan, so the exclusivity refusal passes unless the test
// seeds a plan carrying both fields.
func slashApprovalFixtureWithStage(t *testing.T) (*Server, *fakeApprovalRepo, *slashGitHubRecorder, *auditCompleteAuditFake, *run.Stage, *gatedPlanArtifactRepo) {
	t.Helper()
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)

	stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()
	o := &orchestrator.Orchestrator{Runs: rr}
	arts := newGatedPlanArtifactRepo(rr.GetStage)

	s := New(Config{
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ApprovalRepo: ar,
		AuditRepo:    au,
		Orchestrator: o,
		ArtifactRepo: arts,
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub:      gh,
		Runs:        rr,
		Audit:       au,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	return s, ar, gh, au, stage, arts
}

// refusalEntries returns the recorded approval_comment_refused audit entries
// (E67.24 / #2621). Reads the fake's recorded chain rather than a log line, so
// the assertion is on the durable record an operator would query.
func refusalEntries(t *testing.T, au *auditCompleteAuditFake) []*audit.Entry {
	t.Helper()
	all, err := au.ListForRun(context.Background(), uuid.Nil)
	if err != nil {
		t.Fatalf("ListForRun: %v", err)
	}
	var out []*audit.Entry
	for _, e := range all {
		if e.Category == CategoryApprovalCommentRefused {
			out = append(out, e)
		}
	}
	return out
}

// auditFakeFailingAppend makes AppendChained fail so the best-effort posture of
// the refusal breadcrumb can be asserted. Every other method comes through the
// embedded fake.
type auditFakeFailingAppend struct {
	*auditCompleteAuditFake
}

func (f *auditFakeFailingAppend) AppendChained(_ context.Context, _ audit.ChainAppendParams) (*audit.Entry, error) {
	return nil, errors.New("audit append boom")
}

// TestHandleApprovalCommand_OverCapApprove_SilentReplyComment_NoSubmitNoReplyBreadcrumb
// is the E67.24 / #2621 core proof: an over-cap approve arriving on the SILENT
// reply-comment channel records no approval row, posts NO reply (the deliberate
// suppression is preserved, not quietly replaced by a reply), and leaves exactly
// one approval_comment_refused breadcrumb carrying silent=true and the byte
// figures. Counterfactual (i): deleting the refusal block makes the committed-
// state assertion go RED (the over-cap comment would be recorded).
func TestHandleApprovalCommand_OverCapApprove_SilentReplyComment_NoSubmitNoReplyBreadcrumb(t *testing.T) {
	s, ar, gh, au := slashApprovalFixture(t)

	n := prompt.MaxApprovalConditionBytes + 1
	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         webhook.ApprovalSourceReplyComment,
		Comment:        strings.Repeat("a", n),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	// COMMITTED-STATE: no approval row recorded.
	if len(ar.all) != 0 {
		t.Fatalf("approval rows = %d, want 0 (over-cap reply-comment approve must not Submit)", len(ar.all))
	}
	// The silent suppression is intact: NO comment posted (CONDITION 2 — the
	// breadcrumb is a trace, not a reply).
	if calls := gh.calls(); len(calls) != 0 {
		t.Errorf("posted %d comments, want 0 on the silent channel; bodies %v", len(calls), commentBodies(calls))
	}

	entries := refusalEntries(t, au)
	if len(entries) != 1 {
		t.Fatalf("approval_comment_refused entries = %d, want 1", len(entries))
	}
	var payload struct {
		StageID       string `json:"stage_id"`
		Decision      string `json:"decision"`
		Surface       string `json:"surface"`
		Approver      string `json:"approver"`
		Silent        bool   `json:"silent"`
		Reason        string `json:"reason"`
		Bytes         int    `json:"bytes"`
		MaxBytes      int    `json:"max_bytes"`
		OverflowBytes int    `json:"overflow_bytes"`
	}
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.StageID == "" || entries[0].StageID == nil {
		t.Errorf("entry must be stage-anchored; payload stage_id = %q, entry stage_id = %v", payload.StageID, entries[0].StageID)
	}
	if payload.Decision != string(approval.DecisionApprove) {
		t.Errorf("decision = %q, want approve", payload.Decision)
	}
	if payload.Surface != string(approval.SurfaceGitHubReplyComment) {
		t.Errorf("surface = %q, want %q", payload.Surface, approval.SurfaceGitHubReplyComment)
	}
	if payload.Approver != "alice" {
		t.Errorf("approver = %q, want alice", payload.Approver)
	}
	if !payload.Silent {
		t.Errorf("silent = false, want true on the reply-comment channel")
	}
	if payload.Reason != "over_cap_approve_comment" {
		t.Errorf("reason = %q, want over_cap_approve_comment", payload.Reason)
	}
	if payload.Bytes != n || payload.MaxBytes != prompt.MaxApprovalConditionBytes || payload.OverflowBytes != 1 {
		t.Errorf("byte figures = (%d, %d, %d), want (%d, %d, 1)",
			payload.Bytes, payload.MaxBytes, payload.OverflowBytes, n, prompt.MaxApprovalConditionBytes)
	}
}

// TestHandleApprovalCommand_OverCapApprove_SilentBreadcrumbReadableViaAuditEndpoint
// closes the operator's CONDITION 1 readability claim empirically rather than by
// inference: after the silent refusal, GET /v0/runs/{run_id}/audit?category=
// approval_comment_refused (no allow_unknown) returns 200 with the row — proving
// the new category survives the endpoint's registry-backed category filter
// (#1764) and is therefore reachable by fishhawk_await_audit too.
func TestHandleApprovalCommand_OverCapApprove_SilentBreadcrumbReadableViaAuditEndpoint(t *testing.T) {
	s, _, _, au := slashApprovalFixture(t)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         webhook.ApprovalSourceReplyComment,
		Comment:        strings.Repeat("a", prompt.MaxApprovalConditionBytes+1),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	entries := refusalEntries(t, au)
	if len(entries) != 1 {
		t.Fatalf("approval_comment_refused entries = %d, want 1", len(entries))
	}
	runID := entries[0].RunID
	if runID == nil {
		t.Fatal("recorded entry carries no run id")
	}

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/v0/runs/%s/audit?category=%s", runID, CategoryApprovalCommentRefused), nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (category must pass the registry-backed filter):\n%s", w.Code, w.Body.String())
	}
	var got struct {
		Items []auditEntryResponse `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("filtered read returned %d items, want 1:\n%s", len(got.Items), w.Body.String())
	}
	if got.Items[0].Category != CategoryApprovalCommentRefused {
		t.Errorf("category = %q, want %q", got.Items[0].Category, CategoryApprovalCommentRefused)
	}
}

// TestHandleApprovalCommand_OverCapApprove_SilentAuditAppendFails_StillRefuses
// pins the breadcrumb's best-effort posture: an AppendChained failure must not
// unwind the refusal into an admission, must not turn the silent channel
// talkative, and must not surface an error to the webhook receiver.
func TestHandleApprovalCommand_OverCapApprove_SilentAuditAppendFails_StillRefuses(t *testing.T) {
	s, ar, gh, au := slashApprovalFixture(t)
	s.cfg.AuditRepo = &auditFakeFailingAppend{auditCompleteAuditFake: au}

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         webhook.ApprovalSourceReplyComment,
		Comment:        strings.Repeat("a", prompt.MaxApprovalConditionBytes+1),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand returned %v, want nil (a failed breadcrumb never unwinds)", err)
	}
	if len(ar.all) != 0 {
		t.Errorf("approval rows = %d, want 0 (the refusal still stands)", len(ar.all))
	}
	if calls := gh.calls(); len(calls) != 0 {
		t.Errorf("posted %d comments, want 0; bodies %v", len(calls), commentBodies(calls))
	}
}

// TestHandleApprovalCommand_OverCapReject_SilentReplyComment_RecordedNoBreadcrumb
// is the reject-exemption negative control (approval CONDITION 4): an over-cap
// REJECT on the silent channel is NOT refused — its comment feeds the advisory
// PriorRejectionFeedback channel, not binding conditions — so the approval row IS
// recorded and NO breadcrumb is written. Deleting validateApprovalComment's
// decision != approve exemption makes this go RED on the committed-state read.
func TestHandleApprovalCommand_OverCapReject_SilentReplyComment_RecordedNoBreadcrumb(t *testing.T) {
	s, ar, _, au := slashApprovalFixture(t)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionReject,
		Source:         webhook.ApprovalSourceReplyComment,
		Comment:        strings.Repeat("a", prompt.MaxApprovalConditionBytes+1),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval rows = %d, want 1 (an over-cap reject stays admissible)", len(ar.all))
	}
	if ar.all[0].Decision != approval.DecisionReject {
		t.Errorf("decision = %q, want reject", ar.all[0].Decision)
	}
	if n := len(refusalEntries(t, au)); n != 0 {
		t.Errorf("approval_comment_refused entries = %d, want 0 (a reject is never refused)", n)
	}
}

// TestHandleApprovalCommand_AtCapApprove_SilentReplyComment_NoBreadcrumb pins the
// `>` not `>=` boundary on the silent channel: an exactly-at-cap reply-comment
// approve is recorded and writes no breadcrumb.
func TestHandleApprovalCommand_AtCapApprove_SilentReplyComment_NoBreadcrumb(t *testing.T) {
	s, ar, _, au := slashApprovalFixture(t)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         webhook.ApprovalSourceReplyComment,
		Comment:        strings.Repeat("a", prompt.MaxApprovalConditionBytes),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval rows = %d, want 1 (at-cap reply-comment approve is admitted)", len(ar.all))
	}
	if n := len(refusalEntries(t, au)); n != 0 {
		t.Errorf("approval_comment_refused entries = %d, want 0 at exactly the cap", n)
	}
}

// TestHandleApprovalCommand_OverCapApprove_RefusedNoSubmit pins per-failure-mode
// test 5 and counterfactual control B: an over-cap `/fishhawk approve` comment
// is refused BEFORE Submit — ApprovalRepo.Submit is NOT called (committed-state
// read: len(ar.all)==0) — and a reply names the cap. Deleting the
// issue_approval.go refusal makes this go RED on the no-Submit assertion (the
// over-cap comment would be recorded), not merely on reply text. E67.24 / #2621
// extends it with the breadcrumb assertion (silent=false), so the two channels
// are pinned as differing ONLY in the reply.
func TestHandleApprovalCommand_OverCapApprove_RefusedNoSubmit(t *testing.T) {
	s, ar, gh, au := slashApprovalFixture(t)

	n := prompt.MaxApprovalConditionBytes + 1
	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Comment:        strings.Repeat("a", n),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	// COMMITTED-STATE: no approval row recorded.
	if len(ar.all) != 0 {
		t.Fatalf("approval rows = %d, want 0 (over-cap slash approve must not Submit)", len(ar.all))
	}
	// A reply naming the cap was posted (not silent — this is a slash command).
	var refusal string
	for _, c := range gh.calls() {
		if strings.Contains(c.body, fmt.Sprintf("%d", prompt.MaxApprovalConditionBytes)) {
			refusal = c.body
			break
		}
	}
	if refusal == "" {
		t.Errorf("expected a reply naming the cap %d; got bodies %v",
			prompt.MaxApprovalConditionBytes, commentBodies(gh.calls()))
	}
	// E67.24 / #2621: the non-silent channel leaves the same breadcrumb, flagged
	// silent=false — so an audit consumer needn't know which surface refused.
	entries := refusalEntries(t, au)
	if len(entries) != 1 {
		t.Fatalf("approval_comment_refused entries = %d, want 1", len(entries))
	}
	var payload struct {
		Silent  bool   `json:"silent"`
		Surface string `json:"surface"`
	}
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.Silent {
		t.Errorf("silent = true, want false on the slash channel")
	}
	if payload.Surface != string(approval.SurfaceGitHubComment) {
		t.Errorf("surface = %q, want %q", payload.Surface, approval.SurfaceGitHubComment)
	}
}

// TestHandleApprovalCommand_AtCapApprove_Recorded pins per-failure-mode test 6:
// an exactly-at-cap slash approve is recorded normally (the > not >= boundary
// on the slash channel too).
func TestHandleApprovalCommand_AtCapApprove_Recorded(t *testing.T) {
	s, ar, _, _ := slashApprovalFixture(t)

	n := prompt.MaxApprovalConditionBytes
	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Comment:        strings.Repeat("a", n),
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	if len(ar.all) != 1 {
		t.Fatalf("approval rows = %d, want 1 (at-cap slash approve is admitted)", len(ar.all))
	}
	if ar.all[0].Decision != approval.DecisionApprove {
		t.Errorf("decision = %q, want approve", ar.all[0].Decision)
	}
}

// --- E50.15 / #2656: the raced-advance reply wording ---

// slashRacingRunRepo models a concurrent decision landing between the
// slash-command handler's stage load and its compare-and-swap. advanceErr, when
// set, replaces the state-changed refusal with an ordinary advance error so the
// GENERIC reply branch is exercised too.
type slashRacingRunRepo struct {
	*orchestratorRepo
	advanceErr error
	// fromCalls counts CAS entries, so a test asserting the ABSENCE of a reply
	// can positively assert that the handler REACHED the advance rather than
	// passing on an empty bodies slice a harness that never got there would
	// also produce.
	fromCalls int
}

func (r *slashRacingRunRepo) TransitionStageFrom(_ context.Context, id uuid.UUID, from, to run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	r.fromCalls++
	if r.advanceErr != nil {
		return nil, r.advanceErr
	}
	return nil, run.StageStateChangedError{StageID: id, Expected: from, Actual: run.StageStateSucceeded}
}

// slashApprovalReplies drives one slash/reply-comment approval against a repo
// whose advance refuses, and returns the posted comment bodies plus the repo,
// whose CAS call count proves the handler reached the advance at all.
func slashApprovalReplies(t *testing.T, source webhook.ApprovalSource, advanceErr error) ([]string, *slashRacingRunRepo) {
	t.Helper()
	base := newOrchestratorRepo()
	r := base.seedRun()
	r.TriggerSource = run.TriggerGitHubIssue
	triggerRef := "issue:42"
	r.TriggerRef = &triggerRef
	r.InstallationID = ptrInt64(99)
	r.Repo = "x/y"
	legacyCommentGate(r)
	stage := base.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
	stage.Type = run.StageTypePlan

	rr := &slashRacingRunRepo{orchestratorRepo: base, advanceErr: advanceErr}
	ar := newFakeApprovalRepo()
	au := newAuditCompleteAuditFake()
	gh := newSlashGitHubRecorder()

	s := New(Config{
		RoleResolver: legacyCommentResolver(),
		Addr:         "127.0.0.1:0",
		RunRepo:      rr,
		ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
		ApprovalRepo: ar,
		AuditRepo:    au,
		Orchestrator: &orchestrator.Orchestrator{Runs: base},
		ExternalURL:  "https://app.fishhawk.example.com",
	})
	s.issueNotifier = issuecomment.New(issuecomment.Deps{
		GitHub: gh, Runs: base, Audit: au, ExternalURL: "https://app.fishhawk.example.com",
	})

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo:           "x/y",
		IssueNumber:    42,
		InstallationID: 99,
		SenderLogin:    "alice",
		Decision:       webhook.MatchActionApprove,
		Source:         source,
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	return commentBodies(gh.calls()), rr
}

// TestHandleApprovalCommand_AdvanceStateChanged_AlreadyDecidedReply is the
// criterion pinning the slash-path reply WORDING (operator binding condition 4).
// A superseded approver's action did not FAIL — it lost a race — so the reply
// must say the gate was ALREADY DECIDED and must not claim the run could not
// advance. Any other advance error keeps today's generic wording byte for byte,
// and the reply-comment channel stays silent on both.
func TestHandleApprovalCommand_AdvanceStateChanged_AlreadyDecidedReply(t *testing.T) {
	bodies, _ := slashApprovalReplies(t, webhook.ApprovalSourceSlash, nil)
	var reply string
	for _, b := range bodies {
		if strings.Contains(b, "already decided") {
			reply = b
		}
	}
	if reply == "" {
		t.Fatalf("expected an already-decided reply; got %v", bodies)
	}
	if !strings.Contains(reply, "`succeeded`") {
		t.Errorf("reply should name the state the stage is now in: %q", reply)
	}
	if !strings.Contains(reply, "recorded") {
		t.Errorf("reply should say the approval is still recorded: %q", reply)
	}
	if strings.Contains(reply, "could not advance") {
		t.Errorf("reply must not frame a superseded approval as a failure: %q", reply)
	}
}

// TestHandleApprovalCommand_AdvanceOtherError_KeepsGenericReply pins the
// else-branch: a non-state-changed advance error keeps today's generic failure
// reply, so the new wording is scoped to the raced case alone.
func TestHandleApprovalCommand_AdvanceOtherError_KeepsGenericReply(t *testing.T) {
	bodies, _ := slashApprovalReplies(t, webhook.ApprovalSourceSlash, errors.New("boom"))
	var reply string
	for _, b := range bodies {
		if strings.Contains(b, "could not advance") {
			reply = b
		}
	}
	if reply == "" {
		t.Fatalf("expected the generic advance-failure reply; got %v", bodies)
	}
	if reply != "Approval recorded but the run could not advance. Check the dashboard." {
		t.Errorf("generic reply text drifted: %q", reply)
	}
	for _, b := range bodies {
		if strings.Contains(b, "already decided") {
			t.Errorf("a non-raced advance error must not claim the gate was already decided: %q", b)
		}
	}
}

// TestHandleApprovalCommand_AdvanceStateChanged_ReplyCommentStaysSilent pins the
// silent channel on the new branch: a reply-comment ("+1") approval posts no
// per-call reply, raced or not.
//
// The absence assertions below are guarded by a POSITIVE one (implement-review
// low/test-vacuity): an empty bodies slice is also what a harness that never
// reached the advance would produce, so the test first proves the handler DID
// enter the compare-and-swap and take the raced branch. It is self-standing
// rather than leaning on its siblings sharing slashApprovalReplies.
func TestHandleApprovalCommand_AdvanceStateChanged_ReplyCommentStaysSilent(t *testing.T) {
	bodies, rr := slashApprovalReplies(t, webhook.ApprovalSourceReplyComment, nil)
	if rr.fromCalls != 1 {
		t.Fatalf("TransitionStageFrom calls = %d, want 1 (the handler must reach the raced advance for the silence below to mean anything)", rr.fromCalls)
	}
	for _, b := range bodies {
		if strings.Contains(b, "already decided") || strings.Contains(b, "could not advance") {
			t.Errorf("reply-comment channel must stay silent on a refused advance; got %q", b)
		}
	}
}

// --- two-signal fail-closed run-forge derivation (E45.22 / #2043, HIGH 4) ---

// TestForgeMatchesRun_TwoSignalFailClosed is the eight-cell table behind the
// forgeMatchesRun rewrite. Before it, the helper ignored the run entirely and
// returned normalizeForge(approvalForge) == "github", so a GitHub-sourced
// approval matched EVERY run — including a gitlab_ci one the moment #1861's
// dormant plumbing started minting them.
//
// Each cell drives the REAL HandleApprovalCommand and asserts COMMITTED STATE,
// not an error value: the handler's refusal path returns nil (the stage simply
// matches nothing), so an error-identity assertion would pass with the control
// deleted. What the control actually changes is whether the stage ADVANCES and
// whether an approval ROW is persisted, so that is what each cell reads back.
//
// Cells 3 and 4 are the fail-closed pair that justify TWO signals: in cell 3
// the run's installation_ref is nil (a pre-0076 row, or a mint that forgot to
// stamp it) so the ref signal necessarily says "github" and runner_kind must
// carry the refusal ALONE; in cell 4 the runner_kind hint is still the
// un-locked creation-time github_actions (ADR-045) so the ref must carry it
// ALONE. Deleting either arm of runForge leaves the other cells green.
//
// Cells 7 and 8 are the AUTH-CHANGE IMPACT INVENTORY, asserted empirically
// rather than argued: the two shapes every currently-persisted run has — a
// legacy nil-ref GitHub row and a backfilled bare-decimal GitHub row — both
// still MATCH a GitHub approval, so no existing run loses its approval path.
func TestForgeMatchesRun_TwoSignalFailClosed(t *testing.T) {
	ptr := func(s string) *string { return &s }

	cases := []struct {
		name          string
		approvalForge string // "" / "github" / webhook.ForgeGitLab
		credentialRef string // the APPROVAL's ref (GitLab notes carry one)
		runRef        *string
		runnerKind    string
		wantMatch     bool
	}{
		{
			name:          "1: github approval + github run (bare-decimal ref, github_actions)",
			approvalForge: "", runRef: ptr("12345"), runnerKind: run.RunnerKindGitHubActions,
			wantMatch: true,
		},
		{
			name:          "2: github approval + gitlab run (both signals gitlab)",
			approvalForge: "", runRef: ptr("gitlab:5"), runnerKind: run.RunnerKindGitLabCI,
			wantMatch: false,
		},
		{
			name:          "3: github approval + NIL-ref run whose runner_kind is gitlab_ci",
			approvalForge: "", runRef: nil, runnerKind: run.RunnerKindGitLabCI,
			wantMatch: false,
		},
		{
			name:          "4: github approval + gitlab-ref run whose runner_kind is still github_actions",
			approvalForge: "", runRef: ptr("gitlab:5"), runnerKind: run.RunnerKindGitHubActions,
			wantMatch: false,
		},
		{
			name:          "5: gitlab approval + gitlab run",
			approvalForge: webhook.ForgeGitLab, credentialRef: "gitlab:5",
			runRef: ptr("gitlab:5"), runnerKind: run.RunnerKindGitLabCI,
			wantMatch: true,
		},
		{
			name:          "6: gitlab approval + github run",
			approvalForge: webhook.ForgeGitLab, credentialRef: "gitlab:5",
			runRef: ptr("12345"), runnerKind: run.RunnerKindGitHubActions,
			wantMatch: false,
		},
		{
			name:          "7: github approval + LEGACY nil-ref github_actions run (impact inventory)",
			approvalForge: "", runRef: nil, runnerKind: run.RunnerKindGitHubActions,
			wantMatch: true,
		},
		{
			name:          "8: github approval + BACKFILLED numeric-ref run (impact inventory)",
			approvalForge: "", runRef: ptr("12345"), runnerKind: run.RunnerKindGitHubActions,
			wantMatch: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := newOrchestratorRepo()
			r := rr.seedRun()
			r.TriggerSource = run.TriggerGitHubIssue
			triggerRef := "issue:42"
			r.TriggerRef = &triggerRef
			r.InstallationID = ptrInt64(99)
			r.InstallationRef = tc.runRef
			r.RunnerKind = tc.runnerKind
			r.Repo = "gitlab-org/gitlab-test"
			legacyCommentGate(r)

			stage := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval)
			stage.Type = run.StageTypePlan

			ar := newFakeApprovalRepo()
			au := newAuditCompleteAuditFake()
			gh := newSlashGitHubRecorder()
			o := &orchestrator.Orchestrator{Runs: rr}

			s := New(Config{
				ArtifactRepo: newGatedPlanArtifactRepo(rr.GetStage), // #5392: the exclusivity refusal needs a readable plan
				RoleResolver: legacyCommentResolver(),
				Addr:         "127.0.0.1:0", RunRepo: rr, ApprovalRepo: ar, AuditRepo: au,
				Orchestrator: o, ExternalURL: "https://app.fishhawk.example.com",
			})
			s.issueNotifier = issuecomment.New(issuecomment.Deps{
				GitHub: gh, Runs: rr, Audit: au,
				ExternalURL: "https://app.fishhawk.example.com",
			})

			if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
				Repo: "gitlab-org/gitlab-test", IssueNumber: 42, InstallationID: 99,
				SenderLogin:   "alice",
				Decision:      webhook.MatchActionApprove,
				Source:        webhook.ApprovalSourceSlash,
				Forge:         tc.approvalForge,
				CredentialRef: tc.credentialRef,
			}); err != nil {
				t.Fatalf("HandleApprovalCommand: %v", err)
			}

			// COMMITTED STATE, not the returned error: a refusal and a
			// success both return nil.
			if tc.wantMatch {
				if len(ar.all) != 1 {
					t.Errorf("approval rows = %d, want 1 (the approval must act on this run)", len(ar.all))
				}
				if stage.State == run.StageStateAwaitingApproval {
					t.Errorf("stage state = %q, want it to have advanced off awaiting_approval", stage.State)
				}
				return
			}
			if len(ar.all) != 0 {
				t.Errorf("approval rows = %d, want 0 — a cross-forge approval must not be persisted: %+v", len(ar.all), ar.all)
			}
			if stage.State != run.StageStateAwaitingApproval {
				t.Errorf("stage state = %q, want awaiting_approval (unchanged) — the run advanced under a cross-forge approval", stage.State)
			}
		})
	}
}

// TestRunForgeFromRef pins the ref-scheme reader in isolation, including the
// branches the eight-cell table cannot reach through a run row: a malformed
// ref whose scheme is EMPTY must be returned verbatim rather than normalized to
// "github", or normalizeForge's empty-means-github rule would launder it into a
// match for every GitHub approval.
func TestRunForgeFromRef(t *testing.T) {
	ptr := func(s string) *string { return &s }
	cases := []struct {
		name string
		ref  *string
		want string
	}{
		{"nil ref is github (pre-0076 / un-stamped)", nil, "github"},
		{"empty ref is github", ptr(""), "github"},
		{"bare decimal is github (the canonical github ref)", ptr("12345"), "github"},
		{"gitlab scheme", ptr("gitlab:5"), "gitlab"},
		{"scheme with an empty remainder still reads its scheme", ptr("gitlab:"), "gitlab"},
		{"an unknown scheme passes through verbatim", ptr("bitbucket:9"), "bitbucket"},
		{"a leading colon is NOT laundered into github", ptr(":5"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runForgeFromRef(tc.ref); got != tc.want {
				t.Errorf("runForgeFromRef(%v) = %q, want %q", tc.ref, got, tc.want)
			}
		})
	}
}

// TestRunForge_GitLabWinsOnEitherSignal pins the OR, not the AND: runForge
// treats a run as GitLab when EITHER signal says so, and only calls it GitHub
// when NEITHER does. A nil run keeps the legacy "github" default rather than
// panicking inside an HTTP handler.
func TestRunForge_GitLabWinsOnEitherSignal(t *testing.T) {
	ptr := func(s string) *string { return &s }
	cases := []struct {
		name string
		r    *run.Run
		want string
	}{
		{"nil run defaults to github", nil, "github"},
		{"both signals github", &run.Run{InstallationRef: ptr("12345"), RunnerKind: run.RunnerKindGitHubActions}, "github"},
		{"ref alone says gitlab", &run.Run{InstallationRef: ptr("gitlab:5"), RunnerKind: run.RunnerKindGitHubActions}, webhook.ForgeGitLab},
		{"runner_kind alone says gitlab", &run.Run{InstallationRef: nil, RunnerKind: run.RunnerKindGitLabCI}, webhook.ForgeGitLab},
		{"both say gitlab", &run.Run{InstallationRef: ptr("gitlab:5"), RunnerKind: run.RunnerKindGitLabCI}, webhook.ForgeGitLab},
		{"a local run with no ref is github", &run.Run{RunnerKind: run.RunnerKindLocal}, "github"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runForge(tc.r); got != tc.want {
				t.Errorf("runForge = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- #5392: decomposition / split_proposal exclusivity on the comment channel ---

// seedExclusivityBothArtifact stores the #5392 shape (an identical two-entry
// decomposition and split_proposal) as the stage's standard_v1 plan artifact,
// standing for a plan stored before the upload refusal and the parse rule.
func seedExclusivityBothArtifact(t *testing.T, arts *gatedPlanArtifactRepo, stageID uuid.UUID) {
	t.Helper()
	raw, err := json.Marshal(exclusivityBothPlan(10, []plan.ScopeFile{{Path: "README.md", Operation: "modify"}}))
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	seedStandardPlanArtifact(t, arts.fakeArtifactRepo, stageID, raw)
}

// commentAuditPayloads returns the decoded payloads of every recorded audit
// entry of category, in append order.
func commentAuditPayloads(t *testing.T, au *auditCompleteAuditFake, category string) []map[string]any {
	t.Helper()
	all, err := au.ListForRun(context.Background(), uuid.Nil)
	if err != nil {
		t.Fatalf("ListForRun: %v", err)
	}
	var out []map[string]any
	for _, e := range all {
		if e.Category != category {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		out = append(out, m)
	}
	return out
}

// assertCommentExclusivityRefused asserts the committed state of a #5392
// comment-channel refusal: zero approval rows, the stage still awaiting
// approval, no approval_submitted row, and exactly one approval_comment_refused
// breadcrumb with reason plan_exclusivity, the given cause and silent flag.
// It returns that breadcrumb's payload.
func assertCommentExclusivityRefused(t *testing.T, ar *fakeApprovalRepo, au *auditCompleteAuditFake, stage *run.Stage, cause string, silent bool) map[string]any {
	t.Helper()
	if len(ar.all) != 0 {
		t.Fatalf("approval rows = %d, want 0 (the refusal precedes Submit)", len(ar.all))
	}
	if stage.State != run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want awaiting_approval (nothing transitioned)", stage.State)
	}
	if n := len(commentAuditPayloads(t, au, "approval_submitted")); n != 0 {
		t.Errorf("approval_submitted rows = %d, want 0", n)
	}
	refused := commentAuditPayloads(t, au, CategoryApprovalCommentRefused)
	if len(refused) != 1 {
		t.Fatalf("approval_comment_refused rows = %d, want 1", len(refused))
	}
	p := refused[0]
	if p["reason"] != "plan_exclusivity" {
		t.Errorf("reason = %v, want plan_exclusivity", p["reason"])
	}
	if p["cause"] != cause {
		t.Errorf("cause = %v, want %s", p["cause"], cause)
	}
	if p["silent"] != silent {
		t.Errorf("silent = %v, want %v", p["silent"], silent)
	}
	if p["decision"] != string(approval.DecisionApprove) {
		t.Errorf("decision = %v, want approve", p["decision"])
	}
	return p
}

// TestHandleApprovalCommand_DecompositionWithSplitProposal_Refused pins the
// #5392 comment-channel refusal: a slash approve of a plan stage whose plan
// carries BOTH a decomposition and a split_proposal records no approval row and
// no transition, leaves an approval_comment_refused breadcrumb (reason
// plan_exclusivity, cause carries_both, the counts) and a
// plan_decomposition_with_split_proposal row with channel issue_comment, and
// posts one reply naming the remedy. With the classifier call deleted, Submit
// inserts a row and advanceStage moves the stage to succeeded.
func TestHandleApprovalCommand_DecompositionWithSplitProposal_Refused(t *testing.T) {
	s, ar, gh, au, stage, arts := slashApprovalFixtureWithStage(t)
	seedExclusivityBothArtifact(t, arts, stage.ID)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "alice", Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	p := assertCommentExclusivityRefused(t, ar, au, stage, "carries_both", false)
	if p["sub_plan_count"] != float64(2) || p["split_phase_count"] != float64(2) {
		t.Errorf("breadcrumb counts = (%v, %v), want (2, 2)", p["sub_plan_count"], p["split_phase_count"])
	}
	rows := commentAuditPayloads(t, au, "plan_decomposition_with_split_proposal")
	if len(rows) != 1 {
		t.Fatalf("plan_decomposition_with_split_proposal rows = %d, want 1", len(rows))
	}
	if rows[0]["channel"] != "issue_comment" || rows[0]["stage_id"] != stage.ID.String() ||
		rows[0]["sub_plan_count"] != float64(2) || rows[0]["split_phase_count"] != float64(2) {
		t.Errorf("exclusivity row = %v, want channel issue_comment, this stage, counts (2, 2)", rows[0])
	}
	calls := gh.calls()
	if len(calls) != 1 {
		t.Fatalf("replies = %d, want 1; bodies %v", len(calls), commentBodies(calls))
	}
	if body := calls[0].body; !strings.Contains(body, "mutually exclusive") || !strings.Contains(body, "re-plan with exactly one") ||
		!strings.Contains(body, "Nothing was recorded") {
		t.Errorf("reply = %q, want the mutually-exclusive refusal naming the re-plan remedy", body)
	}
}

// TestHandleApprovalCommand_DecompositionWithSplitProposal_NilArtifactRepo_Refused
// pins the fail-closed leg on this channel: with no artifact store the plan
// cannot be verified, so the approve is refused with cause
// artifact_store_unconfigured and NO plan_decomposition_with_split_proposal
// row (that row is the carries-both record only).
func TestHandleApprovalCommand_DecompositionWithSplitProposal_NilArtifactRepo_Refused(t *testing.T) {
	s, ar, gh, au, stage, _ := slashApprovalFixtureWithStage(t)
	s.cfg.ArtifactRepo = nil

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "alice", Decision: webhook.MatchActionApprove,
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	p := assertCommentExclusivityRefused(t, ar, au, stage, "artifact_store_unconfigured", false)
	if _, ok := p["sub_plan_count"]; ok {
		t.Errorf("breadcrumb carries sub_plan_count on a fail-closed refusal: %v", p)
	}
	if n := len(commentAuditPayloads(t, au, "plan_decomposition_with_split_proposal")); n != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0 on a fail-closed refusal", n)
	}
	calls := gh.calls()
	if len(calls) != 1 || !strings.Contains(calls[0].body, "artifact_store_unconfigured") {
		t.Errorf("replies = %v, want one reply naming artifact_store_unconfigured", commentBodies(calls))
	}
}

// TestHandleApprovalCommand_DecompositionWithSplitProposal_ReplyComment_Silent
// pins the silent channel: a reply-comment "+1" on a plan carrying both is
// refused the same way, recorded with silent=true, and posts NO reply.
func TestHandleApprovalCommand_DecompositionWithSplitProposal_ReplyComment_Silent(t *testing.T) {
	s, ar, gh, au, stage, arts := slashApprovalFixtureWithStage(t)
	seedExclusivityBothArtifact(t, arts, stage.ID)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "alice", Decision: webhook.MatchActionApprove,
		Source: webhook.ApprovalSourceReplyComment,
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}

	assertCommentExclusivityRefused(t, ar, au, stage, "carries_both", true)
	if n := len(commentAuditPayloads(t, au, "plan_decomposition_with_split_proposal")); n != 1 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 1", n)
	}
	if calls := gh.calls(); len(calls) != 0 {
		t.Errorf("posted %d comments, want 0 on the silent channel; bodies %v", len(calls), commentBodies(calls))
	}
}

// TestHandleApprovalCommand_DecompositionWithSplitProposal_RejectNotRefused pins
// the approve-only guard: a REJECT of a plan carrying both is the remedy, so it
// is recorded and fails the stage, with no exclusivity breadcrumb.
func TestHandleApprovalCommand_DecompositionWithSplitProposal_RejectNotRefused(t *testing.T) {
	s, ar, _, au, stage, arts := slashApprovalFixtureWithStage(t)
	seedExclusivityBothArtifact(t, arts, stage.ID)

	if err := s.HandleApprovalCommand(context.Background(), webhook.ApprovalCommandParams{
		Repo: "x/y", IssueNumber: 42, InstallationID: 99,
		SenderLogin: "alice", Decision: webhook.MatchActionReject,
		Comment: "carries both; re-plan",
	}); err != nil {
		t.Fatalf("HandleApprovalCommand: %v", err)
	}
	if len(ar.all) != 1 || ar.all[0].Decision != approval.DecisionReject {
		t.Fatalf("approval rows = %+v, want one reject", ar.all)
	}
	if stage.State == run.StageStateAwaitingApproval {
		t.Errorf("stage state = %q, want it moved by the reject", stage.State)
	}
	if n := len(commentAuditPayloads(t, au, CategoryApprovalCommentRefused)); n != 0 {
		t.Errorf("approval_comment_refused rows = %d, want 0 on a reject", n)
	}
	if n := len(commentAuditPayloads(t, au, "plan_decomposition_with_split_proposal")); n != 0 {
		t.Errorf("plan_decomposition_with_split_proposal rows = %d, want 0 on a reject", n)
	}
}

// TestPlanApproveChannels_EveryApprovalSubmitIsGated is the #5392 channel
// completeness pin, a go/parser sweep over the server package's non-test files.
// It asserts that the functions recording an approval (a .Submit call on an
// ApprovalRepo, or any .Submit call taking an approval.SubmitParams literal)
// are exactly approveStageAs and HandleApprovalCommand; that
// HandleApprovalCommand calls planDecompositionSplitExclusivity before its
// Submit; and that every caller of approveStageAs is a known channel that calls
// its exclusivity gate (checkPlanDecompositionSplitExclusive on the HTTP route,
// planExclusivityAutoDriveHold on the auto-drive arm) before that call. A new
// approval channel then cannot skip the gate unnoticed. devfixtures/apply.go is
// outside this package: a dev fixture seeder, not a serving channel.
func TestPlanApproveChannels_EveryApprovalSubmitIsGated(t *testing.T) {
	fset := token.NewFileSet()
	pkgFiles, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	type fn struct {
		name string
		body *ast.BlockStmt
	}
	var funcs []fn
	for _, path := range pkgFiles {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				funcs = append(funcs, fn{name: fd.Name.Name, body: fd.Body})
			}
		}
	}
	if len(funcs) == 0 {
		t.Fatal("no functions parsed; the sweep must run in the server package directory")
	}

	// firstCall returns the position of the first call in body satisfying match.
	firstCall := func(body *ast.BlockStmt, match func(*ast.CallExpr) bool) token.Pos {
		pos := token.NoPos
		ast.Inspect(body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && match(c) && (pos == token.NoPos || c.Pos() < pos) {
				pos = c.Pos()
			}
			return true
		})
		return pos
	}
	selName := func(c *ast.CallExpr) (recv, name string) {
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", ""
		}
		switch x := sel.X.(type) {
		case *ast.SelectorExpr:
			recv = x.Sel.Name
		case *ast.Ident:
			recv = x.Name
		}
		return recv, sel.Sel.Name
	}
	isSubmit := func(c *ast.CallExpr) bool {
		recv, name := selName(c)
		if name != "Submit" {
			return false
		}
		if recv == "ApprovalRepo" {
			return true
		}
		for _, a := range c.Args {
			if cl, ok := a.(*ast.CompositeLit); ok {
				if sel, ok := cl.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "SubmitParams" {
					return true
				}
			}
		}
		return false
	}
	calls := func(name string) func(*ast.CallExpr) bool {
		return func(c *ast.CallExpr) bool { _, n := selName(c); return n == name }
	}

	submitters := map[string]token.Pos{}
	approveCallers := map[string]token.Pos{}
	for _, f := range funcs {
		if p := firstCall(f.body, isSubmit); p != token.NoPos {
			submitters[f.name] = p
		}
		if p := firstCall(f.body, calls("approveStageAs")); p != token.NoPos {
			approveCallers[f.name] = p
		}
	}

	wantSubmitters := []string{"HandleApprovalCommand", "approveStageAs"}
	var got []string
	for n := range submitters {
		got = append(got, n)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(wantSubmitters, ",") {
		t.Fatalf("functions recording an approval = %v, want exactly %v: a new approval channel must call the #5392 exclusivity classifier (planDecompositionSplitExclusivity) before Submit, then be added here", got, wantSubmitters)
	}

	byName := map[string]*ast.BlockStmt{}
	for _, f := range funcs {
		byName[f.name] = f.body
	}
	if gate := firstCall(byName["HandleApprovalCommand"], calls("planDecompositionSplitExclusivity")); gate == token.NoPos || gate > submitters["HandleApprovalCommand"] {
		t.Errorf("HandleApprovalCommand must call planDecompositionSplitExclusivity before ApprovalRepo.Submit (gate at %v, submit at %v)",
			fset.Position(gate), fset.Position(submitters["HandleApprovalCommand"]))
	}

	// Every approveStageAs caller is a known channel with its gate before the call.
	channelGate := map[string]string{
		"handleSubmitApproval": "checkPlanDecompositionSplitExclusive",
		"AutoDriveRunGate":     "planExclusivityAutoDriveHold",
	}
	for caller, callPos := range approveCallers {
		gateName, known := channelGate[caller]
		if !known {
			t.Errorf("%s calls approveStageAs but is not a known approval channel: gate it on the #5392 exclusivity classifier before the call, then add it to channelGate", caller)
			continue
		}
		if gate := firstCall(byName[caller], calls(gateName)); gate == token.NoPos || gate > callPos {
			t.Errorf("%s must call %s before approveStageAs (gate at %v, approve at %v)",
				caller, gateName, fset.Position(gate), fset.Position(callPos))
		}
	}
	for caller := range channelGate {
		if _, ok := approveCallers[caller]; !ok {
			t.Errorf("expected %s to call approveStageAs; the channel enumeration is stale", caller)
		}
	}
}
