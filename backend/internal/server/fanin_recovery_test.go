package server

import (
	"context"
	"encoding/json"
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

	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// The PR read and both compare consumers see the same local forge. Only
// the default-base compare includes the untouched slice. A delta review
// would still see repair.go, so check both files in the served audit feed.
type recoveryParent struct {
	*fanInFixture
	acc  *run.Stage
	mu   sync.Mutex
	head string
}

func newRecoveryParent(t *testing.T, workflow []byte) *recoveryParent {
	t.Helper()
	f, acc := newFirstFanInFixture(t, workflow)
	setFanInPlanBytes(t, f, admissionPlanBytes(t, nil, []map[string]any{
		{"id": "ac-create", "statement": "create returns 201", "source": "explicit", "source_ref": "#1", "blocking": true},
		{"id": "ac-list", "statement": "list returns 200", "source": "explicit", "source_ref": "#1", "blocking": true},
	}))
	p := &recoveryParent{fanInFixture: f, acc: acc, head: fanInHead}
	f.appendRow(nil, auditcomplete.CategoryIntegrationCommitRecorded, map[string]string{"merge_sha": fanInHead})
	f.s.promptIssueGetterOverride = &stubIssueGetter{}
	srv := httptest.NewServer(http.HandlerFunc(p.serveForge))
	t.Cleanup(srv.Close)
	f.s.cfg.GitHub = &githubclient.Client{BaseURL: srv.URL, Tokens: &fakeTokenProvider{tok: "ghs_t"}, HTTP: srv.Client()}
	return p
}

func (p *recoveryParent) serveForge(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	head := p.head
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/pulls/9"):
		fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","head":{"sha":%q,"ref":%q},"base":{"ref":"main"}}`, head, p.branch)
	case strings.HasSuffix(path, "/git/ref/heads/main"):
		fmt.Fprintf(w, `{"object":{"sha":%q}}`, rebaseBaseTipSHA)
	case strings.Contains(path, "/compare/"):
		_, pair, _ := strings.Cut(path, "/compare/")
		base, ref, _ := strings.Cut(pair, "...")
		if ref != p.branch && ref != head {
			fmt.Fprint(w, `{"total_commits":0,"commits":[]}`)
			return
		}
		extra := ""
		if base == "main" {
			extra = `,{"filename":"slice-only.go","status":"added","changes":1,"patch":"@@ -0,0 +1 @@\n+untouchedSliceHunk"}`
		}
		fmt.Fprintf(w, `{"total_commits":1,"commits":[{"sha":%q}],"files":[{"filename":"repair.go","status":"modified","changes":1,"patch":"@@ -0,0 +1 @@\n+repairHunk"}%s]}`, head, extra)
	default:
		http.NotFound(w, r)
	}
}

func (p *recoveryParent) move(head string) {
	p.mu.Lock()
	p.head = head
	p.mu.Unlock()
}

func (p *recoveryParent) advance() {
	p.t.Helper()
	if _, err := p.s.cfg.Orchestrator.Advance(p.t.Context(), p.parent.ID); err != nil {
		p.t.Fatal(err)
	}
}

func (p *recoveryParent) held(remedy string) {
	p.t.Helper()
	p.assertRecoveryHeld(p.acc, true, remedy)
	p.assertRecoveryHeld(p.acc, false, remedy)
	if p.count("implement_review_started") != 0 || p.state(p.review.ID) != run.StageStatePending {
		p.t.Fatal("review escaped hold")
	}
}

func (p *recoveryParent) rebase(flag bool, state string, trigger bool) {
	p.t.Helper()
	req := rebaseBranchRequest{Confirm: true, RerunFailedVerify: flag}
	if flag {
		req.Reason = "runner lost its workspace"
	}
	w := postRebaseBranch(p.t, p.s, p.parent.ID, req, withRebaseOperator)
	resp := decodeRebase(p.t, w)
	if resp.MergeCandidateVerifyState != state || resp.MergeCandidateVerifyTriggered != trigger || resp.MergeCandidateVerifyRerun != flag || resp.MergeCandidateVerifyRefusal != "" {
		p.t.Fatalf("rebase flag=%t want state=%s trigger=%t: %s", flag, state, trigger, w.Body)
	}
}

func (p *recoveryParent) runImplement(verify bool) {
	t := p.t
	t.Helper()
	if run.AcceptanceIsDispatchable(p.state(p.impl.ID)) {
		w := postHostDispatch(t, p.s, p.parent.ID, p.impl.ID, withHostDispatchOperator)
		if w.Code != 200 || p.state(p.impl.ID) != run.StageStateDispatched {
			t.Fatalf("implement marker %d %s", w.Code, w.Body)
		}
		p.slots.calls = 0 // measure subsequent acceptance admissions separately
	}
	if _, err := p.rr.TransitionStage(t.Context(), p.impl.ID, run.StageStateRunning, nil); err != nil {
		t.Fatal(err)
	}
	w := promptRequestWithCapabilities(t, p.s, p.impl.ID, p.priv, reviewObligationRunnerCapabilities)
	var prompt promptResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &prompt) != nil || prompt.MergeCandidateVerify != verify || prompt.Fixup == verify {
		t.Fatalf("verify=%t prompt %d %.400s", verify, w.Code, w.Body.String())
	}
	if verify {
		if prompt.MergeCandidateVerifyCause != "fan_in" || prompt.MergeCandidateVerifyExpectedHeadSHA != fanInHead || prompt.MergeCandidateVerifyBranch != p.branch || prompt.VerifyCommand != "scripts/test verify" || prompt.MergeCandidateVerifyCandidateID != "" || strings.Contains(prompt.Prompt, firstRepairNote) {
			t.Fatalf("wrong verify-only prompt: cause=%s head=%s branch=%s command=%q", prompt.MergeCandidateVerifyCause, prompt.MergeCandidateVerifyExpectedHeadSHA, prompt.MergeCandidateVerifyBranch, prompt.VerifyCommand)
		}
	} else if prompt.FixupBranch != p.branch || !strings.Contains(prompt.Prompt, firstRepairNote) {
		t.Fatalf("wrong operator prompt on %s", prompt.FixupBranch)
	}
}

func (p *recoveryParent) shipVerify(result, head string) {
	p.t.Helper()
	body, _ := json.Marshal(map[string]any{"outcome": outcomeMergeCandidateVerified, "branch": p.branch, "head_sha": head,
		"merge_candidate_result": result, "merge_candidate_output_tail": fanInTailSentinel})
	w := shipFanInReport(p.t, p.fanInFixture, p.priv, body)
	if w.Code != 200 {
		p.t.Fatalf("verify report %d %s", w.Code, w.Body)
	}
}

func (p *recoveryParent) report(result, head string) {
	p.t.Helper()
	p.shipVerify(result, head)
	p.s.waitBackgroundReviews()
}

func (p *recoveryParent) verdicts() []mergeCandidateVerifiedPayload {
	p.t.Helper()
	var out []mergeCandidateVerifiedPayload
	for _, row := range getAuditFeed(p.t, p.s, p.parent.ID, CategoryMergeCandidateVerified) {
		var v mergeCandidateVerifiedPayload
		if err := json.Unmarshal(row.Payload, &v); err != nil {
			p.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (p *recoveryParent) reviewed(head string) {
	t := p.t
	t.Helper()
	p.s.waitBackgroundReviews()
	starts := getAuditFeed(t, p.s, p.parent.ID, "implement_review_started")
	var payload planreview.ReviewStartedPayload
	if len(starts) != 1 || json.Unmarshal(starts[0].Payload, &payload) != nil {
		t.Fatalf("want one start: %+v", starts)
	}
	rh := payload.ReviewedHead
	calls := p.reviewerPrompts()
	if payload.RoundOrigin != reviewRoundOriginConsolidated || payload.RoundBaseSHA != "main" || payload.HeadSHA != head || rh == nil || rh.SHA != head ||
		rh.DiffMode != planreview.ReviewedHeadDiffFull || !slices.Contains(rh.Files, "slice-only.go") || !slices.Contains(rh.Files, "repair.go") ||
		len(calls) != 1 || !strings.Contains(calls[0], "untouchedSliceHunk") || !strings.Contains(calls[0], "repairHunk") {
		t.Fatalf("review inputs=%d audit=%s%s", len(calls), starts[0].Payload, firstFanInDocHint)
	}
}

func (p *recoveryParent) admit() {
	p.t.Helper()
	if p.state(p.review.ID) != run.StageStatePending {
		p.t.Fatal("early human review")
	}
	w := postHostDispatch(p.t, p.s, p.parent.ID, p.acc.ID, withHostDispatchOperator)
	if w.Code != 200 || p.state(p.acc.ID) != run.StageStateDispatched || p.count(CategoryAcceptanceDispatched) != 1 {
		p.t.Fatalf("acceptance marker %d %s, stage %s", w.Code, w.Body, p.state(p.acc.ID))
	}
}

func (p *recoveryParent) finish(head string) {
	t := p.t
	t.Helper()
	p.reviewed(head)
	for range 2 {
		p.advance()
	}
	p.s.waitBackgroundReviews()
	p.admit()
	// Acceptance settles on the signed raw trace. The signed verdict
	// records evidence against the dispatch anchor.
	w := shipRequest(t, p.s, p.parent.ID, p.acc.ID, "raw", p.priv, []byte("runner trace"), "")
	if w.Code != 202 || p.state(p.acc.ID) != run.StageStateSucceeded {
		t.Fatalf("trace %d %s stage=%s", w.Code, w.Body, p.state(p.acc.ID))
	}
	w = shipAcceptanceRequest(t, p.s, p.parent.ID, p.acc.ID, p.priv, validAcceptanceBytes(t), "")
	p.s.waitBackgroundReviews()
	rows := getAuditFeed(t, p.s, p.parent.ID, CategoryAcceptanceOutcomeRecorded)
	var outcome struct {
		Verdict string `json:"verdict"`
		Head    string `json:"head_sha"`
	}
	if w.Code != 201 || len(rows) != 1 || json.Unmarshal(rows[0].Payload, &outcome) != nil || outcome.Head != head || outcome.Verdict != "passed" ||
		p.state(p.review.ID) != run.StageStateAwaitingApproval || p.count("implement_review_started") != 1 {
		t.Fatalf("signed acceptance %d %s audit=%+v review=%s", w.Code, w.Body, rows, p.state(p.review.ID))
	}
}

func (p *recoveryParent) initialFailure() {
	p.t.Helper()
	p.acc.State = run.StageStatePending
	p.advance()
	p.s.waitBackgroundReviews()
	p.runImplement(true)
	p.report("failed", fanInHead)
	v := p.verdicts()
	if len(v) != 1 || v[0].Result != "failed" || v[0].GateShape != "full" || p.state(p.impl.ID) != run.StageStateSucceeded || p.state(p.acc.ID) != run.StageStateAwaitingHostDispatch || p.count("implement_review_started") != 0 {
		p.t.Fatalf("first failure %+v, implement=%s acceptance=%s", v, p.state(p.impl.ID), p.state(p.acc.ID))
	}
}

func TestFanInRecovery_FailedToAcceptance(t *testing.T) {
	p := newRecoveryParent(t, specRerunFanInAdvisory)
	evidence := p.captureReviewEvidence()
	p.initialFailure()
	seq := getAuditFeed(t, p.s, p.parent.ID, CategoryMergeCandidateVerified)[0].Sequence
	p.rebase(true, "in_flight", true)
	p.held("dispatch the parent implement")
	p.runImplement(true)
	p.held("await the parent implement report")
	// Hold the actual producer between the signed pass and first start.
	// Both admission routes must still refuse this restored implement.
	barrier := &fanInStartBarrier{auditFake: p.au, reached: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(barrier.release) })
	t.Cleanup(release)
	p.s.cfg.AuditRepo = barrier
	p.shipVerify("passed", fanInHead)
	select {
	case <-barrier.reached:
		p.held("plain confirmed")
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("signed pass did not reach first review")
	}
	release()
	p.s.waitBackgroundReviews()
	p.assertParentLevelVerify(evidence())
	p.finish(fanInHead)
	v := p.verdicts()
	triggers := getAuditFeed(t, p.s, p.parent.ID, CategoryStageMergeCandidateVerifyTriggered)
	results := getAuditFeed(t, p.s, p.parent.ID, CategoryMergeCandidateVerified)
	start := getAuditFeed(t, p.s, p.parent.ID, "implement_review_started")
	anchor := getAuditFeed(t, p.s, p.parent.ID, CategoryAcceptanceDispatched)
	if len(triggers) != 2 || len(results) != 3 || len(start) != 1 || len(anchor) != 1 ||
		triggers[0].Sequence >= seq || seq >= results[1].Sequence || results[1].Sequence >= triggers[1].Sequence ||
		triggers[1].Sequence >= results[2].Sequence || results[2].Sequence >= start[0].Sequence || start[0].Sequence >= anchor[0].Sequence {
		t.Fatalf("wrong order: triggers=%v results=%v review=%v acceptance=%v", triggers, results, start, anchor)
	}
	passes, err := p.s.countFixupPasses(t.Context(), p.parent.ID, p.impl.ID)
	if err != nil || passes != 0 || p.count(CategoryStageFixupTriggered) != 0 || v[2].TriggerSequence != triggers[1].Sequence || v[1].VoidsSequence != seq || v[1].Result != "not_executed" || v[2].HeadSHA != fanInHead || v[2].Result != "passed" {
		t.Fatalf("retry audit=%+v passes=%d err=%v", v, passes, err)
	}
}

func (p *recoveryParent) stranded(moved bool) {
	if moved {
		p.seedVerdict("88b0f2da", mergeCandidateResultFailed)
		return
	}
	p.seedRetry("")
	p.seedTrigger(fanInHead)
	p.appendRow(&p.impl.ID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: fanInHead, Cause: mergeCandidateCauseFanIn, Result: mergeCandidateResultNotExecuted, Reason: "reopen_failed", VerifyCommand: "scripts/test verify",
	})
}

func (p *recoveryParent) rerun(held bool) {
	t := p.t
	t.Helper()
	w := postRerun(t, p.s, p.parent.ID.String(), rerunOperator())
	if !held {
		if w.Code != 200 {
			t.Fatalf("review request %d %s", w.Code, w.Body)
		}
		return
	}
	code, details := rerunErr(t, w)
	if w.Code != 502 || code != rerunCodeNotStarted || details["reason"] != "fanin_verify_held" || details["merge_candidate_state"] != "in_flight" ||
		!strings.Contains(w.Body.String(), "await its report") || p.count("implement_review_started") != 0 {
		t.Fatalf("want pass only: %d %s", w.Code, w.Body)
	}
}

func testStrandedParent(t *testing.T, review bool) {
	for _, name := range []string{"void_then_reopen_failed", "moved_88b0f2da"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			p.stranded(name == "moved_88b0f2da")
			p.held("unverified")
			triggers, verdicts := len(mcvTriggerRows(p.au)), len(p.verdicts())
			for i := range 2 {
				if review {
					p.rerun(true)
				} else {
					p.rebase(false, "in_flight", i == 0)
				}
				if len(mcvTriggerRows(p.au)) != triggers+1 || len(p.verdicts()) != verdicts {
					t.Fatal("duplicate pass or another void")
				}
			}
			p.runImplement(true)
			p.held("await the parent implement report")
			p.report("passed", fanInHead)
			p.reviewed(fanInHead)
			p.admit()
		})
	}
}

func TestFanInRecovery_Stranded(t *testing.T)         { testStrandedParent(t, false) }
func TestRerunReview_StrandedFirstFanIn(t *testing.T) { testStrandedParent(t, true) }

func TestFanInRecovery_RetryFailsAgain(t *testing.T) {
	for _, name := range []string{"second_red", "wrong_head"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			p.initialFailure()
			p.rebase(true, "in_flight", true)
			p.runImplement(true)
			if name == "second_red" {
				p.report("failed", fanInHead)
				p.held("rerun_failed_verify:true")
				latest := getAuditFeed(t, p.s, p.parent.ID, CategoryMergeCandidateVerified)
				p.rebase(true, "in_flight", true)
				v := p.verdicts()
				if len(v) != 4 || v[3].VoidsSequence != latest[2].Sequence {
					t.Fatalf("second retry voided wrong failure: %+v", v)
				}
			} else {
				// Delay the automatic D5 producer to exercise the plain
				// operator exit in the gap after not_executed.
				p.s.cfg.Orchestrator.ConsolidatedReview = &fivpReview{}
				p.report("passed", mcvOtherHead)
				v := p.verdicts()
				if len(v) != 3 || v[2].Result != "not_executed" || !strings.Contains(v[2].Reason, "head_mismatch") {
					t.Fatalf("wrong head accepted: %+v", v)
				}
				p.held("unverified")
				p.s.cfg.Orchestrator.ConsolidatedReview = p.s
				p.rebase(false, "in_flight", true)
			}
			p.runImplement(true)
			p.report("passed", fanInHead)
			p.reviewed(fanInHead)
			p.admit()
		})
	}
}

const repairedHead = "after-repair"

func (p *recoveryParent) repair() {
	t := p.t
	t.Helper()
	w := postFixup(t, p.s, p.impl.ID, fixupRequest{OperatorConcern: firstRepairNote})
	if w.Code != 200 || p.count(CategoryStageFixupTriggered) != 1 {
		t.Fatalf("repair %d %s", w.Code, w.Body)
	}
	p.held("dispatch the parent implement")
	p.runImplement(false)
	p.held("await the parent implement report")
}

func (p *recoveryParent) push() {
	t := p.t
	t.Helper()
	p.move(repairedHead)
	body, _ := json.Marshal(map[string]any{"outcome": "fixup_pushed", "branch": p.branch, "base_sha": fanInHead, "head_sha": repairedHead, "files_changed_count": 1})
	w := shipFanInReport(t, p.fanInFixture, p.priv, body)
	if w.Code != 200 || p.count("fixup_pushed") != 1 || p.state(p.impl.ID) != run.StageStateSucceeded {
		t.Fatalf("push %d %s, implement=%s", w.Code, w.Body, p.state(p.impl.ID))
	}
}

// Let the winning producer reach the review start before the other
// producer runs. Both go through the real consolidated review body.
type recoveryAdvanceReview struct {
	s           *Server
	deferReview bool
	called      bool
}

func (d *recoveryAdvanceReview) DispatchConsolidatedReview(ctx context.Context, id uuid.UUID, base, head string) {
	d.called = true
	if !d.deferReview {
		d.s.DispatchConsolidatedReview(ctx, id, base, head)
		d.s.waitBackgroundReviews()
	}
}

func TestFanInRecovery_RepairPushed(t *testing.T) {
	for _, name := range []string{"advance_first", "backstop_first"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			p.initialFailure()
			p.repair()
			d := &recoveryAdvanceReview{s: p.s, deferReview: name == "backstop_first"}
			p.s.cfg.Orchestrator.ConsolidatedReview = d
			p.push()
			p.s.waitBackgroundReviews()
			if !d.called {
				t.Fatal("Advance did not request review")
			}
			p.s.cfg.Orchestrator.ConsolidatedReview = p.s
			p.reviewed(repairedHead)
			if d.deferReview {
				p.s.DispatchConsolidatedReview(t.Context(), p.parent.ID, "main", p.branch)
			}
			p.finish(repairedHead)
			if len(mcvTriggerRows(p.au)) != 1 || p.count(CategoryStageFixupTriggered) != 1 || !strings.Contains(p.reviewerPrompts()[0], firstRepairNote) {
				t.Fatal("expected a single runner-gated repair and the routed concern")
			}
		})
	}
}

func TestFanInRecovery_ResumeFirstReview(t *testing.T) {
	for _, authority := range []string{"advisory", "gating"} {
		workflow := specRerunFanInAdvisory
		if authority == "gating" {
			workflow = fanInVerifySpec
		}
		t.Run(authority+"/pushed", func(t *testing.T) {
			p := newRecoveryParent(t, workflow)
			p.initialFailure()
			p.repair()
			p.s.cfg.PlanReviewers = nil
			p.push()
			p.s.waitBackgroundReviews()
			p.held("restore the reviewer backend")
			p.s.cfg.PlanReviewers = singleReviewerSet{p.reviewer}
			p.resumeReview(repairedHead, "not_required")
		})
		for _, state := range []string{"passed", "not_required"} {
			t.Run(authority+"/"+state, func(t *testing.T) {
				p := newRecoveryParent(t, workflow)
				if state == "passed" {
					p.seedVerdict(fanInHead, "passed")
				} else {
					p.appendRow(&p.impl.ID, "pull_request_opened", map[string]string{"head_sha": fanInHead})
				}
				p.resumeReview(fanInHead, state)
			})
		}
	}
}

func (p *recoveryParent) resumeReview(head, state string) {
	p.t.Helper()
	before := chainLen(p.au)
	for range 2 {
		p.rebase(false, state, false)
		p.reviewed(head)
	}
	if len(mcRows(chainDelta(p.au, before))) != 0 || p.state(p.acc.ID) != run.StageStateAwaitingHostDispatch {
		p.t.Fatal("settled first review changed verification or acceptance" + firstFanInDocHint)
	}
}

func TestFanInRecovery_HeldExits(t *testing.T) {
	for _, name := range strings.Fields(`working_implement in_flight failed_flagged failed_operator_fixup unverified_rebase unverified_reviews_rerun passed_reviews_rerun passed_next_advance gating zero_agents`) {
		t.Run(name, func(t *testing.T) {
			workflow := specRerunFanInAdvisory
			switch name {
			case "gating":
				workflow = fanInVerifySpec
			case "zero_agents":
				workflow = []byte(mcvUndelegatedSpecYAML)
			}
			p := newRecoveryParent(t, workflow)
			head := fanInHead
			pass := true
			switch name {
			case "working_implement", "in_flight":
				p.seedRetry("")
				p.seedTrigger(head)
				if name == "working_implement" {
					p.impl.State = run.StageStateAwaitingHostDispatch
					p.held("fishhawk_dispatch_stage")
				} else {
					// The trigger is visible before implement reopens.
					p.held("await the in-flight")
					if _, err := p.rr.TransitionStage(t.Context(), p.impl.ID, run.StageStatePending, nil); err != nil {
						t.Fatal(err)
					}
				}
			case "failed_flagged", "failed_operator_fixup":
				p.seedRetry("failed")
				if name == "failed_flagged" {
					p.held("rerun_failed_verify:true")
					p.rebase(true, "in_flight", true)
				} else {
					p.held("non-agent operator credential")
					p.repair()
					p.push()
					pass, head = false, repairedHead
				}
			case "unverified_rebase", "unverified_reviews_rerun", "zero_agents":
				p.stranded(false)
				if name == "unverified_reviews_rerun" {
					p.held("reviews/rerun")
					p.rerun(true)
				} else {
					p.held("plain confirmed")
					p.rebase(false, "in_flight", true)
				}
			case "passed_reviews_rerun", "passed_next_advance", "gating":
				pass = false
				p.seedRetry("passed")
				triggers, verdicts := len(mcvTriggerRows(p.au)), len(p.verdicts())
				p.s.cfg.PlanReviewers = nil
				p.held("restore the reviewer backend")
				p.s.cfg.PlanReviewers = singleReviewerSet{p.reviewer}
				if name == "passed_reviews_rerun" {
					p.held("reviews/rerun")
					p.rerun(false)
				} else {
					p.held("plain confirmed")
					if name == "gating" {
						w := postRerun(t, p.s, p.parent.ID.String(), rerunOperator())
						_, details := rerunErr(t, w)
						if w.Code != 409 || details["reason"] != "gating_authority" || !strings.Contains(w.Body.String(), "fishhawk_rebase_run_branch") || strings.Contains(w.Body.String(), "fishhawk_fixup_stage") {
							t.Fatalf("gating remedy %d %s", w.Code, w.Body)
						}
					}
					p.rebase(false, "passed", false)
				}
				p.s.waitBackgroundReviews()
				if len(mcvTriggerRows(p.au)) != triggers || len(p.verdicts()) != verdicts {
					t.Fatal("passed head was voided or reverified")
				}
			}
			if pass {
				p.runImplement(true)
				p.held("await the parent implement report")
				p.report("passed", head)
			}
			if name == "zero_agents" {
				if p.count("implement_review_started") != 0 || len(p.reviewerPrompts()) != 0 {
					t.Fatal("review without agents")
				}
			} else {
				p.reviewed(head)
			}
			p.admit()
		})
	}
}

func (p *recoveryParent) blockReview() (*blockingPlanReviewer, func()) {
	reviewer := newBlockingPlanReviewer(&planreview.ReviewVerdict{Verdict: planreview.VerdictApprove}, "claude-opus-4-8")
	p.s.cfg.PlanReviewers = singleReviewerSet{reviewer}
	release := sync.OnceFunc(func() { close(reviewer.release) })
	p.t.Cleanup(release)
	return reviewer, release
}

func (p *recoveryParent) awaitReview(reviewer *blockingPlanReviewer) {
	p.t.Helper()
	select {
	case <-reviewer.started:
	case <-time.After(timescale.D(5 * time.Second)):
		p.t.Fatal("reviewer did not start")
	}
}

func (p *recoveryParent) refundedRetry() {
	p.seedRepair()
	p.appendRow(&p.impl.ID, CategoryStageFixupRecovered, map[string]any{
		"source_failure_category": "C", "delivered_nothing": true, "restored_state": "succeeded",
	})
	p.appendRow(&p.impl.ID, CategoryStageFixupTriggered, map[string]any{"prior_state": "succeeded"})
}

func TestFanInRecovery_RefundedRetry(t *testing.T) {
	p := newRecoveryParent(t, specRerunFanInAdvisory)
	p.refundedRetry()
	p.impl.State = run.StageStatePending
	p.held("dispatch the parent implement")
	p.impl.State = run.StageStateSucceeded
	p.move(repairedHead)
	p.appendRow(&p.impl.ID, CategoryFixupPushed, map[string]string{"base_sha": fanInHead, "head_sha": repairedHead, "branch": p.branch})
	p.held("plain confirmed")
}

func TestFanInRecovery_HostedAfterStart(t *testing.T) {
	for _, name := range []string{"advance_first", "backstop_first", "refunded_retry"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			if name == "refunded_retry" {
				p.refundedRetry()
			} else {
				p.seedRepair()
			}
			p.move(repairedHead)
			p.appendRow(&p.impl.ID, CategoryFixupPushed, map[string]string{"base_sha": fanInHead, "head_sha": repairedHead, "branch": p.branch})
			p.acc.State = run.StageStatePending
			p.parent.RunnerKind = run.RunnerKindGitHubActions
			o := p.s.cfg.Orchestrator
			gh := &firstReviewDispatch{consolidateGitHub: newConsolidateGitHub(), check: func() {}, released: make(chan struct{}, 2)}
			o.GitHub, o.ActionsWorkflowFile = gh, "run.yml"
			repo := &firstReviewWakeRepo{fanInRepo: p.rr, au: p.au, check: func() {}}
			p.s.cfg.RunRepo = repo
			reviewer, release := p.blockReview()
			if name == "advance_first" {
				p.advance()
			} else {
				p.s.maybeBackstopFixupReReview(t.Context(), p.parent.ID, p.impl, repairedHead, fanInHead)
			}
			p.awaitReview(reviewer)
			starts := getAuditFeed(t, p.s, p.parent.ID, "implement_review_started")
			dispatched := getAuditFeed(t, p.s, p.parent.ID, CategoryAcceptanceDispatched)
			if len(starts) != 1 || len(dispatched) != 1 || starts[0].Sequence >= dispatched[0].Sequence || repo.walks.Load() != 1 || gh.calls.Load() != 1 ||
				p.state(p.acc.ID) != run.StageStateDispatched || p.state(p.review.ID) != run.StageStatePending {
				t.Fatalf("while paused: walks=%d dispatches=%d starts=%v anchors=%v%s", repo.walks.Load(), gh.calls.Load(), starts, dispatched, firstFanInDocHint)
			}
			release()
			p.s.waitBackgroundReviews()
			if p.count("implement_review_started") != 1 || p.count(CategoryAcceptanceDispatched) != 1 || p.state(p.review.ID) != run.StageStatePending {
				t.Fatal("duplicate round, dispatch or premature approval")
			}
		})
	}
}

type recoveryAdmissionResult struct {
	status, dispatches, verdicts int
	acceptance, review           run.StageState
	verdict, head                string
}

func movedAfterStart(t *testing.T, recovery, restart, walk bool) recoveryAdmissionResult {
	t.Helper()
	p := newRecoveryParent(t, specRerunFanInAdvisory)
	if recovery {
		p.seedRetry("passed")
	} else {
		p.seedVerdict(fanInHead, "passed")
	}
	if walk {
		setFanInPlanBytes(t, p.fanInFixture, admissionPlanBytes(t, nil, allSkipWithBasisCriteria))
	}
	reviewer, release := p.blockReview()
	p.s.DispatchConsolidatedReview(t.Context(), p.parent.ID, "main", p.branch)
	p.awaitReview(reviewer)
	p.move(mcvOtherHead)
	status, err := p.s.mergeCandidateVerifyState(t.Context(), p.runRow(), mcvOtherHead)
	if err != nil || status.State != "unverified" {
		t.Fatalf("new head state=%+v err=%v", status, err)
	}
	for range 2 {
		p.advance()
	}
	if p.state(p.review.ID) != run.StageStatePending || p.count("implement_review_started") != 1 {
		t.Fatal("Advance escaped parked acceptance while reviewers paused")
	}
	s := p.s
	if restart {
		cfg := p.s.cfg
		cfg.Orchestrator = &orchestrator.Orchestrator{Runs: p.rr, Audit: p.au, Artifacts: cfg.ArtifactRepo, GitHub: newConsolidateGitHub(), DefaultBranch: cfg.DefaultBranch}
		s = New(cfg)
		t.Cleanup(s.waitBackgroundReviews)
	}
	var w *httptest.ResponseRecorder
	if walk {
		w = postAdmission(t, s, p.acc.ID, testOperatorIdentity())
		var out acceptanceAdmissionResponse
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.ShortCircuited {
			t.Fatalf("walk %d %s", w.Code, w.Body)
		}
	} else {
		w = postHostDispatch(t, s, p.parent.ID, p.acc.ID, withHostDispatchOperator)
	}
	result := recoveryAdmissionResult{status: w.Code, acceptance: p.state(p.acc.ID), review: p.state(p.review.ID), dispatches: p.count(CategoryAcceptanceDispatched)}
	rows := getAuditFeed(t, s, p.parent.ID, CategoryAcceptanceOutcomeRecorded)
	result.verdicts = len(rows)
	if len(rows) > 0 {
		var entry struct {
			Verdict string `json:"verdict"`
			Head    string `json:"head_sha"`
		}
		if err := json.Unmarshal(rows[0].Payload, &entry); err != nil {
			t.Fatal(err)
		}
		result.verdict, result.head = entry.Verdict, entry.Head
	}
	release()
	p.s.waitBackgroundReviews()
	s.waitBackgroundReviews()
	if p.count("implement_review_started") != 1 {
		t.Fatal("more than one round")
	}
	return result
}

func TestFanInRecovery_AfterStartHeadMoves(t *testing.T) {
	for _, name := range []string{"marker", "short_circuit"} {
		t.Run(name, func(t *testing.T) {
			walk := name == "short_circuit"
			for _, restart := range []bool{false, true} {
				ordinary := movedAfterStart(t, false, restart, walk)
				recovered := movedAfterStart(t, true, restart, walk)
				if ordinary != recovered || ordinary.status != 200 ||
					(!walk && (ordinary.acceptance != run.StageStateDispatched || ordinary.review != run.StageStatePending || ordinary.dispatches != 1 || ordinary.verdicts != 0)) ||
					(walk && (ordinary.acceptance != run.StageStateSucceeded || ordinary.verdicts != 1 || ordinary.verdict != "not_validated")) {
					t.Fatalf("restart=%v: ordinary=%+v recovery=%+v%s", restart, ordinary, recovered, firstFanInDocHint)
				}
			}
		})
	}
}

func TestRerunReview_FirstFanInUnconfirmedTrigger(t *testing.T) {
	for _, name := range strings.Fields("changed_head compare_error trigger_error no_trigger wrong_cause wrong_branch") {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			p.seedRetry("")
			p.impl.State = run.StageStateAwaitingHostDispatch
			tr := mergeCandidateVerifyTrigger{
				Branch: p.branch, BaseRef: "main", ExpectedHeadSHA: fanInHead,
				Cause: mergeCandidateCauseFanIn, VerifyCommand: "scripts/test verify",
				PriorState: string(run.StageStateSucceeded),
			}
			switch name {
			case "changed_head":
				p.move(mcvOtherHead)
			case "compare_error":
				p.move("")
			case "trigger_error":
				p.au.listByCategoryErrCategory = CategoryStageMergeCandidateVerifyTriggered
			case "wrong_cause":
				tr.Cause = mergeCandidateCauseBaseAdvance
			case "wrong_branch":
				tr.Branch = "another-branch"
			}
			if name != "no_trigger" {
				p.appendRow(&p.impl.ID, CategoryStageMergeCandidateVerifyTriggered, tr)
			}
			before := len(mcvTriggerRows(p.au))
			w := postRerun(t, p.s, p.parent.ID.String(), rerunOperator())
			code, d := rerunErr(t, w)
			if w.Code != 502 || code != rerunCodeNotStarted || d["reason"] != "compare_failed" || d["merge_candidate_state"] != nil ||
				p.count("implement_review_started") != 0 || len(mcvTriggerRows(p.au)) != before {
				t.Fatalf("unconfirmed trigger described as live: %d %s", w.Code, w.Body)
			}
		})
	}
}

type failedFanInReopen struct{ *fanInRepo }

func (r failedFanInReopen) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if to == run.StageStatePending {
		return nil, fmt.Errorf("injected reopen failure")
	}
	return r.fanInRepo.TransitionStage(ctx, id, to, c)
}

// Pause A either at the start append (inside the dispatch lock) or at
// its verdict read (before that lock). B must never coexist with a stale
// first start while implement is reopened.
func TestFanInRecovery_ConcurrentFirstStart(t *testing.T) {
	for _, route := range []string{"rebase", "D5"} {
		for _, winner := range []string{"review", "verify", "failed_reopen"} {
			t.Run(route+"/"+winner, func(t *testing.T) {
				p := newRecoveryParent(t, specRerunFanInAdvisory)
				p.seedRetry("passed")
				b := &fanInStartBarrier{auditFake: p.au, reached: make(chan struct{}), release: make(chan struct{})}
				release := sync.OnceFunc(func() { close(b.release) })
				defer release()
				reading := make(chan struct{})
				signal := sync.OnceFunc(func() { close(reading) })
				type reviewKey struct{}
				b.onVerdict = func(ctx context.Context) {
					if stageAdmissionHeldBy(ctx, p.impl.ID) {
						signal()
					}
					if winner != "review" && ctx.Value(reviewKey{}) != nil {
						b.once.Do(func() { close(b.reached) })
						<-b.release
					}
				}
				p.s.cfg.AuditRepo = b
				if winner == "failed_reopen" {
					p.s.cfg.RunRepo = failedFanInReopen{p.rr}
				}
				p.s.DispatchConsolidatedReview(context.WithValue(t.Context(), reviewKey{}, true), p.parent.ID, "main", p.branch)
				await := func(ch <-chan struct{}) {
					t.Helper()
					select {
					case <-ch:
					case <-time.After(timescale.D(5 * time.Second)):
						t.Fatal("first review and verify did not make progress")
					}
				}
				await(b.reached)
				p.move(mcvOtherHead)
				p.held("unverified")
				before := chainLen(p.au)
				parent := p.runRow()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if route == "rebase" {
						postRebaseBranch(t, p.s, p.parent.ID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
					} else {
						p.s.holdConsolidatedReviewForFanInVerify(t.Context(), parent, "main", p.branch, mcvOtherHead)
					}
				}()
				await(reading)
				if winner == "review" {
					select {
					case <-done:
						t.Error("verify escaped the paused review append")
					case <-time.After(timescale.D(200 * time.Millisecond)):
					}
				} else {
					await(done)
				}
				release()
				await(done)
				p.s.waitBackgroundReviews()
				writes := mcRows(chainDelta(p.au, before))
				if winner == "review" {
					if len(writes) != 0 || p.state(p.impl.ID) != run.StageStateSucceeded {
						t.Fatalf("verify reopened after the first start: %v%s", deltaCategories(writes), firstFanInDocHint)
					}
					p.reviewed(fanInHead)
					return
				}
				if winner == "failed_reopen" {
					v := p.verdicts()
					last := v[len(v)-1]
					if last.HeadSHA != mcvOtherHead || last.Result != "not_executed" || !strings.Contains(last.Reason, "injected reopen failure") ||
						p.state(p.impl.ID) != run.StageStateSucceeded || p.count("implement_review_started") != 0 {
						t.Fatalf("after failed reopen: last=%+v starts=%d%s", last, p.count("implement_review_started"), firstFanInDocHint)
					}
					p.held("unverified")
					return
				}
				if len(writes) != 1 || writes[0].Category != CategoryStageMergeCandidateVerifyTriggered || p.state(p.impl.ID) != run.StageStatePending {
					t.Fatalf("missing verify for the new head: %v", deltaCategories(writes))
				}
				p.held("dispatch the parent implement")
			})
		}
	}
}

func (f *fanInFixture) assertLiveTipVerify(head string) {
	f.t.Helper()
	rows := mcvTriggerRows(f.au)
	var tr mergeCandidateVerifyTrigger
	if len(rows) != 2 || json.Unmarshal(rows[1].Payload, &tr) != nil || tr.ExpectedHeadSHA != head ||
		tr.Cause != mergeCandidateCauseFanIn || f.state(f.impl.ID) != run.StageStatePending ||
		len(f.reviewerPrompts()) != 0 || f.count("implement_review_started") != 0 {
		f.t.Fatalf("before live tip passed: triggers=%d latest=%+v starts=%d%s", len(rows), tr, f.count("implement_review_started"), firstFanInDocHint)
	}
}

func TestFanInRecovery_RepairLiveTip(t *testing.T) {
	for _, name := range []string{"delivered_nothing", "failed_before_push", "moved_after_push", "unrelated_runner_head"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			p.seedRepair()
			switch name {
			case "delivered_nothing":
				p.appendRow(&p.impl.ID, CategoryStageFixupRecovered, map[string]any{"delivered_nothing": true, "restored_state": "succeeded"})
			case "failed_before_push":
				p.appendRow(&p.impl.ID, CategoryStageFixupRecovered, map[string]any{"source_failure_category": "C", "restored_state": "succeeded"})
			case "moved_after_push":
				p.appendRow(&p.impl.ID, CategoryFixupPushed, map[string]string{"head_sha": repairedHead})
			case "unrelated_runner_head":
				p.appendRow(&p.impl.ID, "pull_request_opened", map[string]string{"head_sha": mcvOtherHead})
			}
			p.move(mcvOtherHead)
			p.dispatch()
			if name == "unrelated_runner_head" {
				if p.count("implement_review_started") != 0 || len(p.reviewerPrompts()) != 0 {
					t.Fatal("reviewed an unrelated runner head" + firstFanInDocHint)
				}
				return
			}
			p.assertLiveTipVerify(mcvOtherHead)
			p.impl.State = run.StageStateRunning
			p.report("passed", mcvOtherHead)
			p.reviewed(mcvOtherHead)
		})
	}
}

func TestFanInRecovery_RebaseReadRefusal(t *testing.T) {
	for _, name := range []string{"stage", "verdict", "forge"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			var logs strings.Builder
			p.s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			private := "private stage fault"
			switch name {
			case "stage":
				p.s.cfg.RunRepo = firstFanInStageFault{p.rr}
			case "forge":
				p.recordingForge(false, "compare")
				private = "private compare error"
			default:
				p.au.listByCategoryErrCategory = CategoryMergeCandidateVerified
				private = "injected ListForRunByCategory error"
			}
			w := postRebaseBranch(t, p.s, p.parent.ID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
			out := decodeRebase(t, w)
			if w.Code != 200 || out.MergeCandidateVerifyRefusal == "" || strings.Contains(w.Body.String(), private) || !strings.Contains(logs.String(), private) {
				t.Fatalf("want static refusal and logged cause: %d %s logs=%s", w.Code, w.Body, logs.String())
			}
		})
	}
}

type fanInNotifyProbe struct {
	pageClassRecorder
	unlocked bool
}

func (p *fanInNotifyProbe) NotifyStatusUpdateForRun(context.Context, uuid.UUID) error {
	p.unlocked = reviewDispatchMu.TryLock()
	if p.unlocked {
		reviewDispatchMu.Unlock()
	}
	return nil
}

func TestFanInRecovery_NotifyAfterUnlock(t *testing.T) {
	p := newRecoveryParent(t, specRerunFanInAdvisory)
	probe := &fanInNotifyProbe{}
	p.s.issueNotifier = probe
	p.s.holdConsolidatedReviewForFanInVerify(t.Context(), p.runRow(), "main", p.branch, fanInHead)
	if !probe.unlocked || p.state(p.impl.ID) != run.StageStatePending {
		t.Fatal("verify notification missing or under reviewDispatchMu" + firstFanInDocHint)
	}
}

func TestFanInRecovery_RepairCommandLostAtStart(t *testing.T) {
	p := newRecoveryParent(t, specRerunFanInAdvisory)
	p.seedRepair()
	p.move(mcvOtherHead)
	r := *p.runRow()
	first, err := p.s.firstFanInRoundFor(t.Context(), &r, p.impl.ID)
	if err != nil || first == nil {
		t.Fatalf("first round proof: %v, %v", first, err)
	}
	// D5 sees a command, but the fenced start sees no command.
	p.parent.WorkflowSpec = []byte(mcvNoVerifySpecYAML)
	ctx := context.WithValue(t.Context(), firstFanInRoundKey{}, first)
	if !p.s.holdConsolidatedReviewForFanInVerify(ctx, &r, "main", p.branch, mcvOtherHead) {
		t.Fatal("a vanished verify command released an unpushed tip" + firstFanInDocHint)
	}
}

func TestFanInRecovery_VouchedRepairTip(t *testing.T) {
	for _, name := range []string{"D5", "plain_rebase", "not_executed", "no_repair", "reviewed", "no_push", "failed", "reopen_failed"} {
		t.Run(name, func(t *testing.T) {
			p := newRecoveryParent(t, specRerunFanInAdvisory)
			if name != "no_repair" {
				p.seedRepair()
			}
			if name == "no_repair" || name == "no_push" {
				p.appendRow(&p.impl.ID, "pull_request_opened", map[string]string{"head_sha": repairedHead})
			} else {
				p.appendRow(&p.impl.ID, CategoryFixupPushed, map[string]string{"head_sha": repairedHead})
			}
			p.move(mcvOtherHead)
			p.appendRow(nil, CategoryOperatorCommitVouched, map[string]string{"vouched_sha": mcvOtherHead})
			if name == "reviewed" {
				p.appendRow(&p.impl.ID, "implement_review_started", map[string]string{"head_sha": repairedHead})
			}
			if name == "no_repair" || name == "reviewed" {
				p.rebase(false, "not_required", false)
				return
			}
			if name == "failed" {
				p.seedVerdict(mcvOtherHead, "failed")
				p.held("rerun_failed_verify:true")
				p.rebase(false, "failed", false)
				p.dispatch()
				if p.count("implement_review_started") != 0 || len(mcvTriggerRows(p.au)) != 2 {
					t.Fatal("failed tip released or retriggered" + firstFanInDocHint)
				}
				return
			}
			p.held("unverified")
			if name == "reopen_failed" {
				p.s.cfg.RunRepo = failedFanInReopen{p.rr}
				rec := postRebaseBranch(t, p.s, p.parent.ID, rebaseBranchRequest{Confirm: true}, withRebaseOperator)
				if why := decodeRebase(t, rec).MergeCandidateVerifyRefusal; !strings.Contains(why, "could not be re-opened") || strings.Contains(why, "injected reopen failure") {
					t.Fatalf("expected static reopen refusal, got %q", why)
				}
				return
			}
			if name == "plain_rebase" {
				p.rebase(false, "in_flight", true)
			} else {
				p.dispatch()
			}
			p.assertLiveTipVerify(mcvOtherHead)
			if name == "plain_rebase" {
				p.rebase(false, "in_flight", false)
			}
			p.impl.State = run.StageStateRunning
			if name == "not_executed" {
				p.report("not_executed", mcvOtherHead)
				p.dispatch()
				if len(mcvTriggerRows(p.au)) != 3 || p.count("implement_review_started") != 0 || len(p.reviewerPrompts()) != 0 {
					t.Fatal("not_executed must leave the vouched tip awaiting verify" + firstFanInDocHint)
				}
				return
			}
			p.report("passed", mcvOtherHead)
			p.reviewed(mcvOtherHead)
			if len(mcvTriggerRows(p.au)) != 2 {
				t.Fatal("duplicate live tip verify" + firstFanInDocHint)
			}
		})
	}
}
