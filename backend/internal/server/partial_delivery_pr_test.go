package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// --- neutralizeClosingReferences (E83.52 / #4085) ---

// TestNeutralizeClosingReferences pins the rewrite table: every active closing
// keyword form aimed at #7 becomes `Refs`, while non-closing mentions, other
// issue numbers, and text inside inline code or fenced blocks are
// byte-preserved. The fenced and inline rows are each the fixture's ONLY
// closing directive, so treating code as active text reddens them. Every
// keyword inflection the neutralizer matches (close/closes/closed,
// fix/fixes/fixed, resolve/resolves/resolved) has a row that is its fixture's
// ONLY closing directive, so narrowing the regex to drop one form leaves that
// body unrewritten and reddens the row for the dropped form. Observed RED rows
// per keyword-drop mutation of the regex literal (each run alone, restored
// after): `close[sd]?` -> `close[sd]` reddens "bare close" and "bare close
// upper"; `fix(?:e[sd])?` -> `fix(?:es)?` reddens "fixed" and "fixed mixed
// case"; `resolve[sd]?` -> `resolves?` reddens "resolved" and "resolved mixed
// case colon". The pre-existing rows stay GREEN under all three.
func TestNeutralizeClosingReferences(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
		n    int
	}{
		{"closes", "Closes #7", "Refs #7", 1},
		{"lowercase", "closes #7", "Refs #7", 1},
		{"closed upper", "CLOSED #7", "Refs #7", 1},
		{"fixes colon", "Fixes: #7", "Refs #7", 1},
		{"resolve", "resolve #7", "Refs #7", 1},
		{"resolves", "resolves #7", "Refs #7", 1},
		{"resolved", "resolved #7", "Refs #7", 1},
		{"fix", "fix #7", "Refs #7", 1},
		{"fixed", "Fixed #7", "Refs #7", 1},
		{"bare close", "close #7", "Refs #7", 1},
		{"bare close upper", "CLOSE #7", "Refs #7", 1},
		{"fixed mixed case", "FiXeD #7", "Refs #7", 1},
		{"resolved mixed case colon", "ReSoLvEd: #7", "Refs #7", 1},
		{"fix space colon", "Fix : #7", "Refs #7", 1},
		{"mid sentence", "This PR closes #7 partially.", "This PR Refs #7 partially.", 1},
		{"two references", "Closes #7\n\nFixes #7", "Refs #7\n\nRefs #7", 2},
		{"bare keyword split across lines keeps the newline", "Closes\n#7", "Refs\n#7", 1},
		{"other number", "Closes #71", "Closes #71", 0},
		{"suffix word", "Closes #7foo", "Closes #7foo", 0},
		{"other issue", "Closes #8", "Closes #8", 0},
		{"see mention", "See #7", "See #7", 0},
		{"refs already", "Refs #7", "Refs #7", 0},
		{"inline code", "Write `Closes #7` to close it.", "Write `Closes #7` to close it.", 0},
		{"keyword then code span", "Closes `x` #7", "Closes `x` #7", 0},
		{"backtick fence", "```\nCloses #7\n```", "```\nCloses #7\n```", 0},
		{"tilde fence", "~~~\nCloses #7\n~~~", "~~~\nCloses #7\n~~~", 0},
		{"inner shorter fence does not close the block", "````\n```\nCloses #7\n````", "````\n```\nCloses #7\n````", 0},
		{"info string line is not a closer", "```\n```go\nCloses #7\n```", "```\n```go\nCloses #7\n```", 0},
		{"active after a closed fence", "```\nCloses #7\n```\nCloses #7", "```\nCloses #7\n```\nRefs #7", 1},
		{"unterminated fence swallows the rest", "```\nCloses #7", "```\nCloses #7", 0},
		{"no issue number", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, n := neutralizeClosingReferences(tc.in, 7)
			if got != tc.want || n != tc.n {
				t.Errorf("neutralizeClosingReferences(%q, 7) = (%q, %d), want (%q, %d)", tc.in, got, n, tc.want, tc.n)
			}
			if hasClosingReference(got, 7) {
				t.Errorf("result %q still carries an active closing reference to #7", got)
			}
		})
	}
}

// TestNeutralizeClosingReferences_NeverLeavesAClosingReference pins the
// invariant against hasClosingReference's OWN reading of a body, including the
// shapes where its whitespace run crosses an elided fence (a keyword and its
// `#7` separated by a code block) or where the keyword-to-colon span crosses
// masked text — there only the keyword may be replaced, so the fence bytes
// survive.
func TestNeutralizeClosingReferences_NeverLeavesAClosingReference(t *testing.T) {
	for _, in := range []string{
		"Closes\n```\nnote\n```\n#7",
		"Fixes\n```\n```\n: #7",
		"closes #7, fixes #7 and resolves: #7",
		"Closes #7\r\nmore",
		"  * Closes #7",
		"`code` Closes #7 `more`",
		"Closes #7`",
		"close Closes #7",
		"Closes\t#7",
	} {
		got, n := neutralizeClosingReferences(in, 7)
		if !hasClosingReference(in, 7) {
			t.Fatalf("fixture %q carries no closing reference; the row tests nothing", in)
		}
		if n == 0 || hasClosingReference(got, 7) {
			t.Errorf("neutralizeClosingReferences(%q) = (%q, %d); want a rewrite leaving no closing reference", in, got, n)
		}
	}
	got, _ := neutralizeClosingReferences("Fixes\n```\n```\n: #7", 7)
	if got != "Refs\n```\n```\n: #7" {
		t.Errorf("a keyword-to-colon span crossing a fence must replace only the keyword; got %q", got)
	}
	if got, n := neutralizeClosingReferences("Closes #7", 0); got != "Closes #7" || n != 0 {
		t.Errorf("issue number 0 must be a no-op; got (%q, %d)", got, n)
	}
}

// --- ship-time guard (reconcileShipIssueReference, #4085 / #5381) ---

// countingArtifactRepo counts plan-artifact lookups so a test can prove a guard
// returned BEFORE the plan was loaded.
type countingArtifactRepo struct {
	*fakeArtifactRepo
	mu    sync.Mutex
	lists int
}

func (c *countingArtifactRepo) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	c.mu.Lock()
	c.lists++
	c.mu.Unlock()
	return c.fakeArtifactRepo.ListForStage(ctx, stageID)
}

func (c *countingArtifactRepo) listCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists
}

// partialDeliveryFixture is a run triggered by `issue:7` (github_issue) with an
// installation, a plan stage holding a standard_v1 artifact with the given
// delivery, and an implement stage, behind a GitHub stub that serves the PR body,
// an OPEN state and the run's derived head ref on GET and captures the PATCH.
type partialDeliveryFixture struct {
	s       *Server
	sf      *signingFake
	rr      *orchestratorRepo
	ar      *countingArtifactRepo
	au      *auditFake
	stub    *stampGitHub
	runRow  *run.Run
	planStg *run.Stage
	implStg *run.Stage
}

const partialDeliveryRemainingScope = "the merge-time remaining-scope comment lands in a later run"

// runBranchLiteral is the branch the runner pushes an implement ship to (runner
// main.go resolveImplementBranchRouting), spelled out independently of
// shipRunBranch.
func runBranchLiteral(runID, stageID uuid.UUID) string {
	return fmt.Sprintf("fishhawk/run-%s/stage-%s", shortID(runID), shortID(stageID))
}

func newPartialDeliveryFixture(t *testing.T, delivery string, prBody string) *partialDeliveryFixture {
	t.Helper()
	f := &partialDeliveryFixture{
		sf:   newSigningFake(),
		rr:   newOrchestratorRepo(),
		ar:   &countingArtifactRepo{fakeArtifactRepo: newFakeArtifactRepo()},
		au:   newAuditFake(),
		stub: &stampGitHub{getBody: prBody, getOpen: true},
	}
	f.runRow = f.rr.seedRun()
	inst := int64(99)
	f.runRow.InstallationID = &inst
	f.runRow.IssueContext = &run.IssueContext{Number: 7, Title: "t"}
	ref := "issue:7"
	f.runRow.TriggerRef = &ref
	f.runRow.TriggerSource = run.TriggerGitHubIssue
	f.planStg = f.rr.seedStage(f.runRow.ID, 0, run.StageStateSucceeded)
	seedDeliveryPlan(t, f.ar, f.planStg.ID, delivery)
	f.implStg = f.rr.seedStage(f.runRow.ID, 1, run.StageStateRunning)
	f.implStg.Type = run.StageTypeImplement
	f.implStg.RequiresApproval = true
	f.stub.getHeadRef = runBranchLiteral(f.runRow.ID, f.implStg.ID)
	f.s = New(Config{
		Addr:         "127.0.0.1:0",
		SigningRepo:  f.sf,
		ArtifactRepo: f.ar,
		AuditRepo:    f.au,
		RunRepo:      f.rr,
		Orchestrator: &orchestrator.Orchestrator{Runs: f.rr},
		GitHub:       newStampGitHubClient(t, f.stub),
	})
	return f
}

// seedDeliveryPlan stores a standard_v1 plan artifact with the given delivery on
// planStageID.
func seedDeliveryPlan(t *testing.T, ar *countingArtifactRepo, planStageID uuid.UUID, delivery string) {
	t.Helper()
	p := plan.Plan{Summary: "Ship one slice.", Delivery: delivery}
	if delivery == plan.DeliveryPartial {
		p.RemainingScope = partialDeliveryRemainingScope
	}
	content, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	sv := "standard_v1"
	ar.fakeArtifactRepo.mu.Lock()
	ar.all = append(ar.all, &artifact.Artifact{
		ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: content,
		CreatedAt: time.Now().UTC(),
	})
	ar.fakeArtifactRepo.mu.Unlock()
}

// dropPlanStage removes the fixture run's plan stage, leaving a legacy run.
func (f *partialDeliveryFixture) dropPlanStage() {
	f.rr.mu.Lock()
	defer f.rr.mu.Unlock()
	var kept []*run.Stage
	for _, st := range f.rr.stagesByRunID[f.runRow.ID] {
		if st.ID != f.planStg.ID {
			kept = append(kept, st)
		}
	}
	f.rr.stagesByRunID[f.runRow.ID] = kept
	delete(f.rr.stagesByID, f.planStg.ID)
}

// setPlanArtifacts replaces every stored artifact (the fixture holds only the plan).
func (f *partialDeliveryFixture) setPlanArtifacts(arts ...*artifact.Artifact) {
	f.ar.fakeArtifactRepo.mu.Lock()
	f.ar.all = arts
	f.ar.fakeArtifactRepo.mu.Unlock()
}

func (f *partialDeliveryFixture) rows(category string) []audit.ChainAppendParams {
	f.au.mu.Lock()
	defer f.au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, p := range f.au.appended {
		if p.Category == category {
			out = append(out, p)
		}
	}
	return out
}

func (f *partialDeliveryFixture) neutralizedRows() []audit.ChainAppendParams {
	return f.rows(categoryPartialDeliveryClosingReferenceNeutralized)
}

func (f *partialDeliveryFixture) github() (getCalled, patchCalled bool, patchBody string) {
	f.stub.mu.Lock()
	defer f.stub.mu.Unlock()
	return f.stub.getCalled, f.stub.patchCalled, f.stub.patchBody
}

// reconcile calls the guard directly for the fixture's implement stage.
func (f *partialDeliveryFixture) reconcile(runID uuid.UUID, prNumber int) {
	f.s.reconcileShipIssueReference(context.Background(), runID, f.implStg.ID, prNumber)
}

// shipPartialDelivery drives the REAL ship handler with an agent PR body.
func (f *partialDeliveryFixture) ship(t *testing.T) int {
	t.Helper()
	return f.shipBytes(t, validPRBytes(t))
}

// shipBytes drives the REAL ship handler with the given upload bytes.
func (f *partialDeliveryFixture) shipBytes(t *testing.T, upload []byte) int {
	t.Helper()
	priv, _ := f.sf.issue(t, f.runRow.ID)
	w := shipPRRequest(t, f.s, f.runRow.ID, f.implStg.ID, priv, upload, "")
	return w.Code
}

func rowPayload(t *testing.T, row audit.ChainAppendParams) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatalf("decode %s payload: %v", row.Category, err)
	}
	return payload
}

// assertGuardRows pins the guard's rows: exactly wantAppended appended rows with
// the given reference (when non-empty), wantNeutralized neutralized rows, and
// the skipped rows' reasons and causes in order.
func (f *partialDeliveryFixture) assertGuardRows(t *testing.T, wantAppended string, wantNeutralized int, wantSkipped ...[2]string) {
	t.Helper()
	appended := f.rows(categoryIssueReferenceAppended)
	switch {
	case wantAppended == "" && len(appended) != 0:
		t.Errorf("issue_reference_appended rows = %d, want 0", len(appended))
	case wantAppended != "":
		if len(appended) != 1 {
			t.Errorf("issue_reference_appended rows = %d, want 1", len(appended))
		} else {
			p := rowPayload(t, appended[0])
			if p["issue_number"] != float64(7) || p["pr_number"] != float64(42) || p["reference"] != wantAppended {
				t.Errorf("appended payload = %v, want issue_number 7, pr_number 42, reference %s", p, wantAppended)
			}
			if appended[0].ActorKind == nil || *appended[0].ActorKind != audit.ActorSystem || appended[0].StageID == nil || *appended[0].StageID != f.implStg.ID {
				t.Errorf("appended row actor/stage = %v/%v, want system on the implement stage", appended[0].ActorKind, appended[0].StageID)
			}
		}
	}
	if n := len(f.neutralizedRows()); n != wantNeutralized {
		t.Errorf("neutralized rows = %d, want %d", n, wantNeutralized)
	}
	skipped := f.rows(categoryIssueReferenceSkipped)
	if len(skipped) != len(wantSkipped) {
		t.Fatalf("issue_reference_skipped rows = %d, want %d (%v)", len(skipped), len(wantSkipped), wantSkipped)
	}
	for i, want := range wantSkipped {
		p := rowPayload(t, skipped[i])
		gotCause, _ := p["cause"].(string)
		if p["reason"] != want[0] || gotCause != want[1] || p["issue_number"] != float64(7) {
			t.Errorf("skipped row %d = %v, want reason %q cause %q issue_number 7", i, p, want[0], want[1])
		}
	}
}

func skip(reason, cause string) [2]string { return [2]string{reason, cause} }

const agentClosingBody = "## Summary\n\n- ship one slice\n\nCloses #7\n"

// stubNoReferenceBody stands for the runner's stub body: no closing reference.
const stubNoReferenceBody = "## Summary\n\n- ship it\n"

// --- pure helpers ---

func TestShipIssueNumber(t *testing.T) {
	ref := func(s string) *string { return &s }
	for _, tc := range []struct {
		name     string
		ref      *string
		ic       *run.IssueContext
		wantN    int
		wantFrom bool
	}{
		{"trigger ref only", ref("issue:7"), nil, 7, true},
		{"issue context only", nil, &run.IssueContext{Number: 7}, 7, false},
		{"trigger ref wins", ref("issue:7"), &run.IssueContext{Number: 9}, 7, true},
		{"neither", nil, nil, 0, false},
		{"pr ref falls back to issue context", ref("pr:3"), &run.IssueContext{Number: 7}, 7, false},
		{"malformed issue ref", ref("issue:x"), nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, from := shipIssueNumber(&run.Run{TriggerRef: tc.ref, IssueContext: tc.ic})
			if n != tc.wantN || from != tc.wantFrom {
				t.Errorf("shipIssueNumber = (%d, %v), want (%d, %v)", n, from, tc.wantN, tc.wantFrom)
			}
		})
	}
}

func TestShipAppendExclusion(t *testing.T) {
	for _, tc := range []struct {
		src  run.TriggerSource
		from bool
		want string
	}{
		{run.TriggerScheduled, true, shipAppendCauseScheduled},
		{run.TriggerOnDemand, true, shipAppendCauseOnDemand},
		{run.TriggerGitHubIssue, false, shipAppendCauseIssueContextFallback},
		{run.TriggerGitHubIssue, true, ""},
		{run.TriggerAlert, true, ""},
		{run.TriggerCLI, true, ""},
		{run.TriggerUI, true, ""},
	} {
		if got := shipAppendExclusion(tc.src, tc.from); got != tc.want {
			t.Errorf("shipAppendExclusion(%q, %v) = %q, want %q", tc.src, tc.from, got, tc.want)
		}
	}
}

func TestShipRunBranch(t *testing.T) {
	runID, stageID := uuid.New(), uuid.New()
	if got, want := shipRunBranch(&run.Run{ID: runID}, stageID), runBranchLiteral(runID, stageID); got != want {
		t.Errorf("ordinary run branch = %q, want %q", got, want)
	}
	parent, idx := uuid.New(), 2
	child := &run.Run{ID: uuid.New(), DecomposedFrom: &parent, SliceIndex: &idx}
	if got, want := shipRunBranch(child, stageID), orchestrator.SliceBranch(parent, 2); got != want {
		t.Errorf("decomposed child branch = %q, want %q", got, want)
	}
}

func TestAppendIssueReference(t *testing.T) {
	for _, tc := range []struct{ body, keyword, want string }{
		{"", "Closes", "Closes #7\n"},
		{" \n\n", "Closes", "Closes #7\n"},
		{"body", "Closes", "body\n\nCloses #7\n"},
		{"body\n\n\n", "Refs", "body\n\nRefs #7\n"},
	} {
		if got := appendIssueReference(tc.body, tc.keyword, 7); got != tc.want {
			t.Errorf("appendIssueReference(%q, %q) = %q, want %q", tc.body, tc.keyword, got, tc.want)
		}
	}
}

// ii3Body's keyword-to-colon span crosses a masked fence, so neutralization
// replaces only `Fixes` and leaves no active `Refs #7`; its unclosed trailing
// fence makes an appended `Refs #7` inactive too (II3).
const ii3Body = "Fixes\n```\n```\n: #7\n\n```\nunterminated"

func TestPlanShipIssueReferenceEdit(t *testing.T) {
	const fence = "## S\n\n```\nunterminated"
	ii3Neutralized, _ := neutralizeClosingReferences(ii3Body, 7)
	for _, tc := range []struct {
		name           string
		body           string
		partial, allow bool
		want           shipReferenceEdit
	}{
		{"partial closes rewritten", "Closes #7", true, true, shipReferenceEdit{body: "Refs #7", rewritten: 1}},
		{"partial no reference gains refs", "## S\n", true, true, shipReferenceEdit{body: "## S\n\nRefs #7\n", appended: shipReferenceAppendedRefs}},
		{"partial already refs", "Refs #7", true, true, shipReferenceEdit{body: "Refs #7"}},
		{"partial no reference not allowed", "## S\n", true, false, shipReferenceEdit{body: "## S\n", withheld: shipSkipAppendNotAllowed}},
		{"partial rewritten not allowed", "Closes #7", true, false, shipReferenceEdit{body: "Refs #7", rewritten: 1}},
		// UU3 isolated: a rewrite that leaves no active Refs, with the append
		// refused, still writes no withheld row.
		{"partial rewritten without active refs not allowed writes no withheld", ii3Body, true, false, shipReferenceEdit{body: ii3Neutralized, rewritten: 1}},
		{"partial no reference unclosed fence", fence, true, true, shipReferenceEdit{body: fence, withheld: shipSkipUnclosedFence}},
		{"partial rewrite kept when append inactive", ii3Body, true, true, shipReferenceEdit{body: ii3Neutralized, rewritten: 1, withheld: shipSkipUnclosedFence}},
		{"full no reference gains closes", "## S\n", false, true, shipReferenceEdit{body: "## S\n\nCloses #7\n", appended: shipReferenceAppendedCloses}},
		{"full empty body", "", false, true, shipReferenceEdit{body: "Closes #7\n", appended: shipReferenceAppendedCloses}},
		{"full already closes", "Closes #7", false, true, shipReferenceEdit{body: "Closes #7"}},
		{"full code span only", "`Closes #7`", false, true, shipReferenceEdit{body: "`Closes #7`\n\nCloses #7\n", appended: shipReferenceAppendedCloses}},
		{"full refs only gains closes", "Refs #7", false, true, shipReferenceEdit{body: "Refs #7\n\nCloses #7\n", appended: shipReferenceAppendedCloses}},
		{"full unclosed fence", fence, false, true, shipReferenceEdit{body: fence, withheld: shipSkipUnclosedFence}},
		{"full not allowed", "## S\n", false, false, shipReferenceEdit{body: "## S\n", withheld: shipSkipAppendNotAllowed}},
		{"full not allowed already closes", "Closes #7", false, false, shipReferenceEdit{body: "Closes #7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := planShipIssueReferenceEdit(tc.body, 7, tc.partial, tc.allow); got != tc.want {
				t.Errorf("planShipIssueReferenceEdit(%q, partial=%v, allow=%v) = %+v, want %+v", tc.body, tc.partial, tc.allow, got, tc.want)
			}
		})
	}
}

// --- through the REAL ship handler ---

// TestShipPullRequest_FullDelivery_AppendsClosingReference: a full or absent
// delivery's live body with no active closing reference is PATCHed to end with
// `Closes #7`, recorded by one appended row. Deleting the create-path call
// (CF1) leaves the PATCH unsent.
func TestShipPullRequest_FullDelivery_AppendsClosingReference(t *testing.T) {
	for _, tc := range []struct{ name, delivery, body string }{
		{"full", plan.DeliveryFull, stubNoReferenceBody},
		{"absent delivery", "", stubNoReferenceBody},
		{"closes only in a code span", plan.DeliveryFull, "## Summary\n\nWrite `Closes #7` to close it.\n"},
		{"refs only", plan.DeliveryFull, "## Summary\n\nRefs #7\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPartialDeliveryFixture(t, tc.delivery, tc.body)
			if code := f.ship(t); code != http.StatusCreated {
				t.Fatalf("ship status = %d, want 201", code)
			}
			assertClosesAppended(t, f, tc.body)
		})
	}
}

func assertClosesAppended(t *testing.T, f *partialDeliveryFixture, body string) {
	t.Helper()
	_, patched, got := f.github()
	if !patched {
		t.Fatal("EditPullRequest was not called; the PR does not close #7 on merge")
	}
	if !strings.HasPrefix(got, strings.TrimRight(body, "\n")) || !strings.HasSuffix(got, "Closes #7\n") || !hasClosingReference(got, 7) {
		t.Errorf("patched body must keep the live body and end with an active `Closes #7`:\n%s", got)
	}
	f.assertGuardRows(t, shipReferenceAppendedCloses, 0)
}

func TestShipPullRequest_LegacyNoPlanStage_AppendsClosingReference(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, stubNoReferenceBody)
	f.dropPlanStage()
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201", code)
	}
	assertClosesAppended(t, f, stubNoReferenceBody)
}

// TestShipPullRequest_WebhookRun_AppendsClosingReference: a webhook-dispatched
// run carries no IssueContext, only the `issue:7` TriggerRef the prompt renders
// its bullet from. CF7 (parse "") reads 0 and sends nothing.
func TestShipPullRequest_WebhookRun_AppendsClosingReference(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.runRow.IssueContext = nil
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201", code)
	}
	assertClosesAppended(t, f, stubNoReferenceBody)
}

// TestShipPullRequest_Replay_AppendsClosingReference: the first ship 500s at
// the pull_request_opened append, BEFORE the create-path guard, so only the
// replay call can PATCH (CF2). A failed stage's replay never calls the guard
// (CF22); a cancelled stage or a closed PR refuses the append (UU6), and an
// identical second replay writes no second skipped row (UU5).
func TestShipPullRequest_Replay_AppendsClosingReference(t *testing.T) {
	firstShip := func(t *testing.T) *partialDeliveryFixture {
		t.Helper()
		f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
		f.au.appendErrCategory = "pull_request_opened"
		if code := f.ship(t); code != http.StatusInternalServerError {
			t.Fatalf("first ship = %d, want 500 at the pull_request_opened append", code)
		}
		if got, patched, _ := f.github(); got || patched {
			t.Fatalf("first ship reached the forge (get=%v patch=%v); the replay would not be isolated", got, patched)
		}
		f.au.appendErrCategory = ""
		return f
	}
	replay := func(t *testing.T, f *partialDeliveryFixture) {
		t.Helper()
		if code := f.ship(t); code != http.StatusOK {
			t.Fatalf("replay = %d, want 200 idempotent", code)
		}
	}
	t.Run("running stage appends", func(t *testing.T) {
		f := firstShip(t)
		replay(t, f)
		assertClosesAppended(t, f, stubNoReferenceBody)
	})
	t.Run("failed stage sends nothing", func(t *testing.T) {
		f := firstShip(t)
		f.implStg.State = run.StageStateFailed
		replay(t, f)
		if got, patched, _ := f.github(); got || patched {
			t.Errorf("failed-stage replay reached the forge (get=%v patch=%v)", got, patched)
		}
		f.assertGuardRows(t, "", 0)
	})
	t.Run("cancelled stage refuses the append", func(t *testing.T) {
		f := firstShip(t)
		f.implStg.State = run.StageStateCancelled
		replay(t, f)
		replay(t, f)
		if got, patched, _ := f.github(); got || patched {
			t.Errorf("cancelled-stage replay reached the forge (get=%v patch=%v)", got, patched)
		}
		f.assertGuardRows(t, "", 0, skip(shipSkipAppendNotAllowed, shipAppendCauseStageNotLive))
	})
	t.Run("closed pr refuses the append", func(t *testing.T) {
		f := firstShip(t)
		f.stub.mu.Lock()
		f.stub.getOpen = false
		f.stub.mu.Unlock()
		replay(t, f)
		replay(t, f)
		if _, patched, _ := f.github(); patched {
			t.Error("closed-PR replay PATCHed the body")
		}
		f.assertGuardRows(t, "", 0, skip(shipSkipAppendNotAllowed, shipAppendCausePRNotOpen))
	})
}

// TestShipPullRequest_PartialDelivery_RewritesClosingReference is the guard's
// neutralize path through the REAL ship handler: a partial plan's PR body that
// still carries `Closes #7` is PATCHed to `Refs #7`, and exactly one system-actor
// row records the rewrite; nothing is appended.
func TestShipPullRequest_PartialDelivery_RewritesClosingReference(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201", code)
	}
	_, patched, body := f.github()
	if !patched {
		t.Fatal("EditPullRequest was not called; the partial plan's PR still closes #7")
	}
	if hasClosingReference(body, 7) || !strings.Contains(body, "Refs #7") {
		t.Errorf("rewritten body must reference #7 without closing it:\n%s", body)
	}
	rows := f.neutralizedRows()
	if len(rows) != 1 {
		t.Fatalf("neutralized audit rows = %d, want 1", len(rows))
	}
	payload := rowPayload(t, rows[0])
	if payload["issue_number"] != float64(7) || payload["pr_number"] != float64(42) || payload["rewritten"] != float64(1) {
		t.Errorf("audit payload = %v, want issue_number 7, pr_number 42, rewritten 1", payload)
	}
	if rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorSystem {
		t.Errorf("audit actor = %v, want system", rows[0].ActorKind)
	}
	if rows[0].StageID == nil || *rows[0].StageID != f.implStg.ID {
		t.Errorf("audit stage = %v, want the implement stage", rows[0].StageID)
	}
	f.assertGuardRows(t, "", 1)
}

// TestShipPullRequest_PartialDelivery_AppendsRefsWhenAbsent: a partial body with
// no reference gains `Refs #7` (CF18).
func TestShipPullRequest_PartialDelivery_AppendsRefsWhenAbsent(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, stubNoReferenceBody)
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201", code)
	}
	_, patched, body := f.github()
	if !patched || !strings.HasSuffix(body, "Refs #7\n") || hasClosingReference(body, 7) {
		t.Fatalf("partial body must gain `Refs #7` and no closing reference (patched=%v):\n%s", patched, body)
	}
	f.assertGuardRows(t, shipReferenceAppendedRefs, 0)
}

// TestShipPullRequest_PartialDelivery_AlreadyAdvancedStage pins approval
// condition C1: the guard sits OUTSIDE the `implement && running` terminal
// drive, so the non-gated flow — whose implement stage the trace handler already
// advanced to succeeded before the PR upload arrives — is guarded too. With the
// call moved inside that conditional, this stage shape never reaches it.
func TestShipPullRequest_PartialDelivery_AlreadyAdvancedStage(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
	f.implStg.State = run.StageStateSucceeded
	f.implStg.RequiresApproval = false
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201", code)
	}
	_, patched, body := f.github()
	if !patched || hasClosingReference(body, 7) {
		t.Fatalf("already-advanced implement stage was not guarded (patched=%v):\n%s", patched, body)
	}
	f.assertGuardRows(t, "", 1)
}

// TestShipPullRequest_PartialDelivery_EditErrorRecordsNothing pins that the
// audit row is appended ONLY after EditPullRequest succeeds — the check reads
// the COMMITTED chain after the call, so an append moved above the edit reddens
// it — and that a forge failure never unwinds the ship response.
func TestShipPullRequest_PartialDelivery_EditErrorRecordsNothing(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
	f.stub.patchStatus = http.StatusInternalServerError
	if code := f.ship(t); code != http.StatusCreated {
		t.Fatalf("ship status = %d, want 201 despite the edit failure", code)
	}
	if _, patched, _ := f.github(); !patched {
		t.Fatal("EditPullRequest was not attempted; the fixture does not reach the edit")
	}
	f.assertGuardRows(t, "", 0)
}

// --- the guard directly ---

// TestReconcileShipIssueReference_PlanUnreadableSkips: the strict plan read
// reports each unreadable shape with its cause and the guard appends nothing.
// The bodies carry NO reference, so a loader mutated to report legacy (CF5,
// CF10-CF14) GETs and PATCHes `Closes #7`. UU8: under a partial parent the
// lenient read still neutralizes a `Closes #7` body, and appends nothing.
func TestReconcileShipIssueReference_PlanUnreadableSkips(t *testing.T) {
	sv := "standard_v1"
	for _, tc := range []struct {
		name   string
		body   string
		mutate func(t *testing.T, f *partialDeliveryFixture)
		cause  string
		// neutralize: the lenient partial read rewrites the body (UU8).
		neutralize bool
	}{
		{name: "undecodable artifact", cause: shipPlanCauseUndecodable,
			mutate: func(_ *testing.T, f *partialDeliveryFixture) {
				f.setPlanArtifacts(&artifact.Artifact{ID: uuid.New(), StageID: f.planStg.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: json.RawMessage(`[]`)})
			}},
		{name: "plan stage without artifact", cause: shipPlanCauseArtifactMissing,
			mutate: func(_ *testing.T, f *partialDeliveryFixture) { f.setPlanArtifacts() }},
		{name: "depth-cap self cycle", cause: shipPlanCauseDepthCap,
			mutate: func(_ *testing.T, f *partialDeliveryFixture) {
				f.dropPlanStage()
				self := f.runRow.ID
				f.runRow.ParentRunID = &self
			}},
		{name: "nil artifact repo", cause: shipPlanCauseRepoUnset,
			mutate: func(_ *testing.T, f *partialDeliveryFixture) { f.s.cfg.ArtifactRepo = nil }},
		{name: "artifact list error", cause: shipPlanCauseLoadError,
			mutate: func(_ *testing.T, f *partialDeliveryFixture) { f.ar.listErr = errors.New("artifact store down") }},
		{name: "plan stage without artifact under a partial parent", cause: shipPlanCauseArtifactMissing,
			body: agentClosingBody, neutralize: true,
			mutate: func(t *testing.T, f *partialDeliveryFixture) {
				f.setPlanArtifacts()
				parent := f.rr.seedRun()
				parentPlan := f.rr.seedStage(parent.ID, 0, run.StageStateSucceeded)
				seedDeliveryPlan(t, f.ar, parentPlan.ID, plan.DeliveryPartial)
				f.runRow.ParentRunID = &parent.ID
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = stubNoReferenceBody
			}
			f := newPartialDeliveryFixture(t, plan.DeliveryFull, body)
			tc.mutate(t, f)
			f.reconcile(f.runRow.ID, 42)
			// An identical replay writes no second row (UU5); the stub then serves
			// the body the first call sent, as GitHub would.
			if _, patched, sent := f.github(); patched {
				f.stub.mu.Lock()
				f.stub.getBody = sent
				f.stub.mu.Unlock()
			}
			f.reconcile(f.runRow.ID, 42)
			got, patched, patchBody := f.github()
			if tc.neutralize {
				if !patched || hasClosingReference(patchBody, 7) || strings.Contains(patchBody, "Closes #7") {
					t.Fatalf("lenient partial read must neutralize the body (patched=%v):\n%s", patched, patchBody)
				}
				f.assertGuardRows(t, "", 1, skip(shipSkipPlanUnreadable, tc.cause))
				return
			}
			if got || patched {
				t.Errorf("unreadable plan reached the forge (get=%v patch=%v)", got, patched)
			}
			f.assertGuardRows(t, "", 0, skip(shipSkipPlanUnreadable, tc.cause))
		})
	}
}

// TestReconcileShipIssueReference_UnreadablePlanNeutralizeOnly (UU8): under a
// partial parent the lenient read lets the guard read the PR, but a body with no
// reference gains nothing and writes no second skipped row; the plan_unreadable
// row already explains the missing append.
func TestReconcileShipIssueReference_UnreadablePlanNeutralizeOnly(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.setPlanArtifacts()
	parent := f.rr.seedRun()
	parentPlan := f.rr.seedStage(parent.ID, 0, run.StageStateSucceeded)
	seedDeliveryPlan(t, f.ar, parentPlan.ID, plan.DeliveryPartial)
	f.runRow.ParentRunID = &parent.ID
	f.reconcile(f.runRow.ID, 42)
	got, patched, _ := f.github()
	if !got || patched {
		t.Errorf("neutralize-only read: get=%v patch=%v, want a read and no edit", got, patched)
	}
	f.assertGuardRows(t, "", 0, skip(shipSkipPlanUnreadable, shipPlanCauseArtifactMissing))
}

// TestReconcileShipIssueReference_ForeignPRNotEdited (II1): a PR whose head.ref
// is not this run's derived branch is read and never edited, recorded once
// (UU5). CF4 (`if false {`) PATCHes `Closes #7` onto PR 99.
func TestReconcileShipIssueReference_ForeignPRNotEdited(t *testing.T) {
	for _, tc := range []struct {
		name, delivery, body, headRef string
		pr                            int
	}{
		{"foreign pr number", plan.DeliveryFull, stubNoReferenceBody, "fishhawk/run-deadbeef/stage-deadbeef", 99},
		{"empty head ref", plan.DeliveryFull, stubNoReferenceBody, "", 42},
		{"partial closes under a foreign ref", plan.DeliveryPartial, agentClosingBody, "fishhawk/run-deadbeef/stage-deadbeef", 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPartialDeliveryFixture(t, tc.delivery, tc.body)
			f.stub.getHeadRef = tc.headRef
			f.reconcile(f.runRow.ID, tc.pr)
			f.reconcile(f.runRow.ID, tc.pr)
			got, patched, _ := f.github()
			if !got || patched {
				t.Errorf("foreign PR: get=%v patch=%v, want a read and no edit", got, patched)
			}
			skipped := f.rows(categoryIssueReferenceSkipped)
			if len(skipped) != 1 {
				t.Fatalf("skipped rows = %d, want 1", len(skipped))
			}
			p := rowPayload(t, skipped[0])
			if p["reason"] != shipSkipPRNotRunBranch || p["pr_number"] != float64(tc.pr) || p["head_ref"] != nil {
				t.Errorf("skipped payload = %v, want reason pr_not_run_branch, pr_number %d and no head ref", p, tc.pr)
			}
			if n := len(f.rows(categoryIssueReferenceAppended)) + len(f.neutralizedRows()); n != 0 {
				t.Errorf("appended+neutralized rows = %d, want 0", n)
			}
		})
	}
}

// TestReconcileShipIssueReference_SkipBranches pins every early return and
// withheld append on the guard itself.
func TestReconcileShipIssueReference_SkipBranches(t *testing.T) {
	scheduled := func(f *partialDeliveryFixture) { f.runRow.TriggerSource = run.TriggerScheduled }
	for _, tc := range []struct {
		name     string
		delivery string
		body     string
		mutate   func(f *partialDeliveryFixture) (runID uuid.UUID, prNumber int)
		wantGet  bool
		skipped  [][2]string
	}{
		// No-row cases.
		{name: "run load fails", delivery: plan.DeliveryPartial, body: agentClosingBody,
			mutate: func(*partialDeliveryFixture) (uuid.UUID, int) { return uuid.New(), 42 }},
		{name: "no installation", delivery: plan.DeliveryPartial, body: agentClosingBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.runRow.InstallationID = nil
				return f.runRow.ID, 42
			}},
		{name: "no github client", delivery: plan.DeliveryPartial, body: agentClosingBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.s.cfg.GitHub = nil
				return f.runRow.ID, 42
			}},
		// No dedicated guard: GetPullRequest refuses a non-positive number before
		// any request (so no GET reaches the stub), landing on the get-error skip.
		{name: "no pr number", delivery: plan.DeliveryPartial, body: agentClosingBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) { return f.runRow.ID, 0 }},
		{name: "unparseable repo", delivery: plan.DeliveryPartial, body: agentClosingBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.runRow.Repo = "not-a-repo"
				return f.runRow.ID, 42
			}},
		{name: "get pr fails", delivery: plan.DeliveryPartial, body: agentClosingBody, wantGet: true,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.stub.getStatus = http.StatusInternalServerError
				return f.runRow.ID, 42
			}},
		{name: "full already closes", delivery: plan.DeliveryFull, body: agentClosingBody, wantGet: true},
		{name: "absent delivery already closes", delivery: "", body: agentClosingBody, wantGet: true},
		{name: "partial already refs", delivery: plan.DeliveryPartial, wantGet: true,
			body: "## Summary\n\nRefs #7\n\n`Closes #7` is documented here only.\n"},
		// Skipped-row cases.
		{name: "scheduled full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate:  func(f *partialDeliveryFixture) (uuid.UUID, int) { scheduled(f); return f.runRow.ID, 42 },
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseScheduled)}},
		{name: "on_demand full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.runRow.TriggerSource = run.TriggerOnDemand
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseOnDemand)}},
		{name: "issue context fallback full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				ref := "pr:3"
				f.runRow.TriggerRef = &ref
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseIssueContextFallback)}},
		{name: "full ending in an unclosed fence", delivery: plan.DeliveryFull, wantGet: true,
			body:    "## Summary\n\n```\nunterminated",
			skipped: [][2]string{skip(shipSkipUnclosedFence, "")}},
		{name: "partial ending in an unclosed fence", delivery: plan.DeliveryPartial, wantGet: true,
			body:    "## Summary\n\n```\nunterminated",
			skipped: [][2]string{skip(shipSkipUnclosedFence, "")}},
		{name: "scheduled partial without reference", delivery: plan.DeliveryPartial, body: stubNoReferenceBody, wantGet: true,
			mutate:  func(f *partialDeliveryFixture) (uuid.UUID, int) { scheduled(f); return f.runRow.ID, 42 },
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseScheduled)}},
		// UU6 liveness refusals.
		{name: "failed run full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.runRow.State = run.StateFailed
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseRunNotLive)}},
		{name: "cancelled run full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.runRow.State = run.StateCancelled
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseRunNotLive)}},
		{name: "failed stage full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.implStg.State = run.StageStateFailed
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseStageNotLive)}},
		{name: "cancelled stage full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.implStg.State = run.StageStateCancelled
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseStageNotLive)}},
		{name: "superseded stage full", delivery: plan.DeliveryFull, body: stubNoReferenceBody,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.implStg.State = run.StageStateSuperseded
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCauseStageNotLive)}},
		{name: "closed pr full", delivery: plan.DeliveryFull, body: stubNoReferenceBody, wantGet: true,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.stub.getOpen = false
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCausePRNotOpen)}},
		{name: "closed pr partial without reference", delivery: plan.DeliveryPartial, body: stubNoReferenceBody, wantGet: true,
			mutate: func(f *partialDeliveryFixture) (uuid.UUID, int) {
				f.stub.getOpen = false
				return f.runRow.ID, 42
			},
			skipped: [][2]string{skip(shipSkipAppendNotAllowed, shipAppendCausePRNotOpen)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPartialDeliveryFixture(t, tc.delivery, tc.body)
			runID, prNumber := f.runRow.ID, 42
			if tc.mutate != nil {
				runID, prNumber = tc.mutate(f)
			}
			f.reconcile(runID, prNumber)
			got, patched, _ := f.github()
			if got != tc.wantGet {
				t.Errorf("GetPullRequest called = %v, want %v", got, tc.wantGet)
			}
			if patched {
				t.Error("EditPullRequest called on a skip branch")
			}
			f.assertGuardRows(t, "", 0, tc.skipped...)
		})
	}
}

// TestReconcileShipIssueReference_StageUnreadableRefusesAppend: a stage the
// guard cannot read refuses the append (fail closed, UU6).
func TestReconcileShipIssueReference_StageUnreadableRefusesAppend(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	missing := uuid.New()
	f.s.reconcileShipIssueReference(context.Background(), f.runRow.ID, missing, 42)
	if got, patched, _ := f.github(); got || patched {
		t.Errorf("unreadable stage reached the forge (get=%v patch=%v)", got, patched)
	}
	skipped := f.rows(categoryIssueReferenceSkipped)
	if len(skipped) != 1 || rowPayload(t, skipped[0])["cause"] != shipAppendCauseStageNotLive {
		t.Errorf("skipped rows = %+v, want one stage_not_live row", skipped)
	}
}

// TestReconcileShipIssueReference_NonDiffRunsStillNeutralize (II5, UU3, UU6): a
// partial run whose append is refused still has its `Closes #7` rewritten, and
// writes no skipped row.
func TestReconcileShipIssueReference_NonDiffRunsStillNeutralize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f *partialDeliveryFixture)
	}{
		{"scheduled", func(f *partialDeliveryFixture) { f.runRow.TriggerSource = run.TriggerScheduled }},
		{"on_demand", func(f *partialDeliveryFixture) { f.runRow.TriggerSource = run.TriggerOnDemand }},
		{"issue context fallback", func(f *partialDeliveryFixture) {
			ref := "pr:3"
			f.runRow.TriggerRef = &ref
		}},
		{"failed stage", func(f *partialDeliveryFixture) { f.implStg.State = run.StageStateFailed }},
		{"cancelled run", func(f *partialDeliveryFixture) { f.runRow.State = run.StateCancelled }},
		{"closed pr", func(f *partialDeliveryFixture) { f.stub.getOpen = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
			tc.mutate(f)
			f.reconcile(f.runRow.ID, 42)
			_, patched, body := f.github()
			if !patched || hasClosingReference(body, 7) || !strings.Contains(body, "Refs #7") {
				t.Fatalf("partial `Closes #7` must still be neutralized (patched=%v):\n%s", patched, body)
			}
			f.assertGuardRows(t, "", 1)
		})
	}
	// UU3 isolated: a scheduled partial run whose rewrite leaves no active Refs
	// (the II3 shape) is neutralized and writes no append_not_allowed row.
	t.Run("scheduled rewrite without active refs", func(t *testing.T) {
		f := newPartialDeliveryFixture(t, plan.DeliveryPartial, ii3Body)
		f.runRow.TriggerSource = run.TriggerScheduled
		f.reconcile(f.runRow.ID, 42)
		want, _ := neutralizeClosingReferences(ii3Body, 7)
		if _, patched, body := f.github(); !patched || body != want {
			t.Fatalf("PATCH = %v %q, want the neutralized body %q", patched, body, want)
		}
		f.assertGuardRows(t, "", 1)
	})
}

// TestReconcileShipIssueReference_PartialRewriteKeptWhenAppendInactive (II3):
// the rewrite ships without the inactive Refs line (CF20).
func TestReconcileShipIssueReference_PartialRewriteKeptWhenAppendInactive(t *testing.T) {
	updated, rewritten := neutralizeClosingReferences(ii3Body, 7)
	if rewritten != 1 || hasRefsReference(updated, 7) {
		t.Fatalf("fixture guard: neutralize(%q) = (%q, %d); want one rewrite and no active Refs #7", ii3Body, updated, rewritten)
	}
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, ii3Body)
	f.reconcile(f.runRow.ID, 42)
	_, patched, body := f.github()
	if !patched || body != updated {
		t.Fatalf("PATCH = %v %q, want the neutralized body %q without an appended line", patched, body, updated)
	}
	f.assertGuardRows(t, "", 1, skip(shipSkipUnclosedFence, ""))
}

// TestReconcileShipIssueReference_NoIssueSkipsBeforePlanLoad pins the ordering:
// a run naming no issue returns before the plan is loaded and before any forge
// call or row, even when its plan is partial.
func TestReconcileShipIssueReference_NoIssueSkipsBeforePlanLoad(t *testing.T) {
	prRef := "pr:3"
	for _, tc := range []struct {
		ic  *run.IssueContext
		ref *string
	}{{nil, nil}, {&run.IssueContext{Number: 0}, nil}, {nil, &prRef}} {
		f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
		f.runRow.IssueContext, f.runRow.TriggerRef = tc.ic, tc.ref
		f.reconcile(f.runRow.ID, 42)
		if n := f.ar.listCount(); n != 0 {
			t.Errorf("issue context %+v ref %v: plan artifacts listed %d time(s), want 0", tc.ic, tc.ref, n)
		}
		if got, patched, _ := f.github(); got || patched {
			t.Errorf("issue context %+v ref %v: forge called (get=%v patch=%v), want none", tc.ic, tc.ref, got, patched)
		}
		f.assertGuardRows(t, "", 0)
	}
}

// TestReconcileShipIssueReference_AppendEditErrorRecordsNothing reads the
// COMMITTED chain after a failed PATCH: no row of any guard category (CF21).
func TestReconcileShipIssueReference_AppendEditErrorRecordsNothing(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.stub.patchStatus = http.StatusInternalServerError
	f.reconcile(f.runRow.ID, 42)
	if _, patched, _ := f.github(); !patched {
		t.Fatal("EditPullRequest was not attempted; the fixture does not reach the edit")
	}
	f.assertGuardRows(t, "", 0)
}

// TestReconcileShipIssueReference_AppendAuditFailure: the appended line stands
// when only its audit append fails.
func TestReconcileShipIssueReference_AppendAuditFailure(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.au.appendErrCategory = categoryIssueReferenceAppended
	f.reconcile(f.runRow.ID, 42)
	if _, patched, body := f.github(); !patched || !hasClosingReference(body, 7) {
		t.Fatalf("the appended line must stand when only the audit append fails (patched=%v):\n%s", patched, body)
	}
	f.assertGuardRows(t, "", 0)
}

// TestReconcileShipIssueReference_AuditAppendFailure pins the neutralize
// branch's best-effort audit: the forge rewrite stands (the PATCH landed) even
// though the audit append failed, and nothing panics or retries.
func TestReconcileShipIssueReference_AuditAppendFailure(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryPartial, agentClosingBody)
	f.au.appendErrCategory = categoryPartialDeliveryClosingReferenceNeutralized
	f.reconcile(f.runRow.ID, 42)
	_, patched, body := f.github()
	if !patched || hasClosingReference(body, 7) {
		t.Fatalf("the PR body rewrite must stand when only the audit append fails (patched=%v):\n%s", patched, body)
	}
	f.assertGuardRows(t, "", 0)
}

// TestReconcileShipIssueReference_SkippedAuditFailure: a failed skipped-row
// append makes no forge call and does not panic.
func TestReconcileShipIssueReference_SkippedAuditFailure(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.setPlanArtifacts()
	f.au.appendErrCategory = categoryIssueReferenceSkipped
	f.reconcile(f.runRow.ID, 42)
	if got, patched, _ := f.github(); got || patched {
		t.Errorf("forge called (get=%v patch=%v), want none", got, patched)
	}
	f.assertGuardRows(t, "", 0)
}

// TestReconcileShipIssueReference_SkippedDedupReadFailure: when the chain read
// that de-duplicates a skipped row fails, the row is still written.
func TestReconcileShipIssueReference_SkippedDedupReadFailure(t *testing.T) {
	f := newPartialDeliveryFixture(t, plan.DeliveryFull, stubNoReferenceBody)
	f.setPlanArtifacts()
	f.au.listByCategoryErrCategory = categoryIssueReferenceSkipped
	f.reconcile(f.runRow.ID, 42)
	f.reconcile(f.runRow.ID, 42)
	f.assertGuardRows(t, "", 0,
		skip(shipSkipPlanUnreadable, shipPlanCauseArtifactMissing),
		skip(shipSkipPlanUnreadable, shipPlanCauseArtifactMissing))
}

// TestLoadShipPlan_MatchesApprovedPlan guards drift against
// loadApprovedPlanForRun's selection on every readable shape.
func TestLoadShipPlan_MatchesApprovedPlan(t *testing.T) {
	check := func(t *testing.T, f *partialDeliveryFixture, runID uuid.UUID, wantSummary string) {
		t.Helper()
		strict, cause := f.s.loadShipPlan(context.Background(), runID)
		approved, err := f.s.loadApprovedPlanForRun(context.Background(), runID)
		if cause != "" || err != nil {
			t.Fatalf("loadShipPlan cause %q, loadApprovedPlanForRun err %v", cause, err)
		}
		if (strict == nil) != (approved == nil) || (strict != nil && (strict.Summary != approved.Summary || strict.Summary != wantSummary)) {
			t.Errorf("loadShipPlan = %+v, loadApprovedPlanForRun = %+v, want summary %q", strict, approved, wantSummary)
		}
	}
	t.Run("fixture", func(t *testing.T) {
		f := newPartialDeliveryFixture(t, plan.DeliveryPartial, "")
		check(t, f, f.runRow.ID, "Ship one slice.")
	})
	t.Run("newer of two artifacts", func(t *testing.T) {
		f := newPartialDeliveryFixture(t, plan.DeliveryFull, "")
		content, _ := json.Marshal(plan.Plan{Summary: "newer", Delivery: plan.DeliveryFull})
		sv := "standard_v1"
		f.ar.fakeArtifactRepo.mu.Lock()
		f.ar.all = append(f.ar.all, &artifact.Artifact{ID: uuid.New(), StageID: f.planStg.ID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: content, CreatedAt: time.Now().UTC().Add(time.Hour)})
		f.ar.fakeArtifactRepo.mu.Unlock()
		check(t, f, f.runRow.ID, "newer")
	})
	t.Run("retry child walks to its parent", func(t *testing.T) {
		f := newPartialDeliveryFixture(t, plan.DeliveryFull, "")
		child := f.rr.seedRun()
		child.ParentRunID = &f.runRow.ID
		check(t, f, child.ID, "Ship one slice.")
	})
	t.Run("legacy", func(t *testing.T) {
		f := newPartialDeliveryFixture(t, plan.DeliveryFull, "")
		f.dropPlanStage()
		check(t, f, f.runRow.ID, "")
	})
}

// TestPartialDeliveryPlan reports the shared helper's three outcomes: partial,
// full, and no loadable plan (no ArtifactRepo → nil plan → false).
func TestPartialDeliveryPlan(t *testing.T) {
	partial := newPartialDeliveryFixture(t, plan.DeliveryPartial, "")
	if p, ok := partial.s.partialDeliveryPlan(context.Background(), partial.runRow.ID); !ok || p == nil || p.RemainingScope != partialDeliveryRemainingScope {
		t.Errorf("partial plan: got (%v, %v), want the partial plan and true", p, ok)
	}
	full := newPartialDeliveryFixture(t, plan.DeliveryFull, "")
	if _, ok := full.s.partialDeliveryPlan(context.Background(), full.runRow.ID); ok {
		t.Error("full plan reported partial")
	}
	full.s.cfg.ArtifactRepo = nil
	if p, ok := full.s.partialDeliveryPlan(context.Background(), full.runRow.ID); ok || p != nil {
		t.Errorf("no artifact repo: got (%v, %v), want (nil, false)", p, ok)
	}
}

// --- plan-upload delivery rule (E83.52 / #4085 acceptance failure) ---

// deliveryShipBody returns a schema-shaped plan body (one drivable criterion)
// with the top-level delivery / remaining_scope keys set; an empty value omits
// the key. Unlike withDelivery it validates nothing, so it can build the
// schema-invalid partial-without-remaining_scope shape too.
func deliveryShipBody(t *testing.T, delivery, remainingScope string) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(acceptancePlanBody(t, []map[string]any{drivableCriterion("c1")}, nil), &m); err != nil {
		t.Fatalf("decode plan body: %v", err)
	}
	if delivery != "" {
		m["delivery"] = delivery
	}
	if remainingScope != "" {
		m["remaining_scope"] = remainingScope
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal plan body: %v", err)
	}
	return out
}

// TestShipPlan_DeliveryRule_RefusedAtUpload drives the REAL
// POST /v0/runs/{id}/plan route with each delivery / remaining_scope shape the
// schema description and plan.Parse call invalid, and reads COMMITTED state
// after the call: 400 plan_invalid with details.error naming the rule, and no
// artifact row (assertNoSideEffects). handleShipPlan never reaches plan.Parse,
// so before the rule moved into plan.Validate the full+remaining_scope,
// remaining_scope-only and whitespace-only shapes shipped 201 (the acceptance
// failure at 1628eded).
//
// Counterfactual (run): make plan.Validate skip checkDeliveryBytes → the
// "full with remaining_scope", "remaining_scope only" and "partial with
// whitespace" rows go RED (201, artifact stored); the schema row stays green.
func TestShipPlan_DeliveryRule_RefusedAtUpload(t *testing.T) {
	for _, tc := range []struct {
		name, delivery, remaining, wantInError string
	}{
		{"partial without remaining_scope", plan.DeliveryPartial, "", "remaining_scope"},
		{"full with remaining_scope", plan.DeliveryFull, "x", "only valid with delivery: partial"},
		{"remaining_scope only", "", "the rest", "only valid with delivery: partial"},
		{"partial with whitespace remaining_scope", plan.DeliveryPartial, "   ", "non-blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSurfaceRefusalHarness(t)
			code, resp := h.ship(t, deliveryShipBody(t, tc.delivery, tc.remaining))
			if code != http.StatusBadRequest {
				t.Errorf("plan status = %d, want 400:\n%s", code, resp)
			} else {
				env := decodePlanInvalid(t, resp)
				if env.Error.Code != "plan_invalid" {
					t.Errorf("error.code = %q, want plan_invalid", env.Error.Code)
				}
				if !strings.Contains(env.Error.Details.Error, tc.wantInError) {
					t.Errorf("details.error = %q, want it to name the rule (%q)", env.Error.Details.Error, tc.wantInError)
				}
			}
			h.assertNoSideEffects(t)
		})
	}
}

// TestShipPlan_DeliveryRule_ValidPartialAdmitted is the narrowness control: a
// partial plan carrying a non-blank remaining_scope ships 201, its artifact is
// stored and the plan stage reaches awaiting_approval.
func TestShipPlan_DeliveryRule_ValidPartialAdmitted(t *testing.T) {
	h := newSurfaceRefusalHarness(t)
	code, resp := h.ship(t, deliveryShipBody(t, plan.DeliveryPartial, "the merge-time comment lands in a later run"))
	if code != http.StatusCreated {
		t.Fatalf("plan status = %d, want 201:\n%s", code, resp)
	}
	arts, err := h.art.ListForStage(context.Background(), h.plan.ID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	if len(arts) != 1 {
		t.Errorf("artifact rows for the plan stage = %d, want 1", len(arts))
	}
	h.rr.mu.Lock()
	got := h.rr.stagesByID[h.plan.ID]
	h.rr.mu.Unlock()
	if got.State != run.StageStateAwaitingApproval {
		t.Errorf("plan stage state = %q, want awaiting_approval", got.State)
	}
}
