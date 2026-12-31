package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// review_rerun_test.go pins POST /v0/runs/{run_id}/reviews/rerun (#4219): the
// end-to-end clearing of the review-coverage hold, one test per refusal (each
// reading COMMITTED state: no review_round_rerun_requested row and no new
// round), auth, the 502 rebuild failure, two concurrent POSTs, the rerun_of
// wire shape and the marker-reachability guard.

const rerunHead = "headsha1"

func rerunOperator() Identity {
	return Identity{Subject: "github:op", TokenID: uuid.NewString(), Scopes: []string{"write:runs"}}
}

func postRerun(t *testing.T, s *Server, runID string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID+"/reviews/rerun", nil)
	req.SetPathValue("run_id", runID)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	rec := httptest.NewRecorder()
	s.handleRerunReview(rec, req)
	return rec
}

// rerunErr decodes the error envelope's code and details.
func rerunErr(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %s: %v", rec.Body.String(), err)
	}
	return body.Error.Code, body.Error.Details
}

// seedFailedConsolidatedRound seeds a settled consolidated round whose only
// reviewer failed — the d3b1d915 parent round — and returns its sequence.
func seedFailedConsolidatedRound(t *testing.T, f *redispatchFixture) int64 {
	t.Helper()
	f.seedPlanArtifact(t, validPlanBytes(t), "approved-plan", true)
	seq := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginConsolidated, "consolidated-base", rerunHead))
	f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "provider quota exhausted", Authority: planreview.AuthorityAdvisory})
	return seq
}

// assertNothingRerun reads committed state: no review_round_rerun_requested
// row and no implement_review_started after seq.
func assertNothingRerun(t *testing.T, f *redispatchFixture, seq int64) {
	t.Helper()
	if n := len(redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested)); n != 0 {
		t.Errorf("%s rows = %d, want 0 (a refused re-run writes nothing)", categoryReviewRoundRerunRequested, n)
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", seq); n != 0 {
		t.Errorf("new implement rounds = %d, want 0", n)
	}
}

// TestRerunReview_ClearsCoverageHold is the end-to-end: a decomposed parent
// whose consolidated round failed (and whose slices were never reviewed) is
// HELD by reviewCoverageRefusal; the re-run rebuilds ComparePatch(base, head),
// re-dispatches under the re-run marker (bypassing the same-head dedup), the
// reviewer returns a verdict, and the hold clears.
//
// COUNTERFACTUALS: drop the dedup-guard bypass term → the rebuilt round dedups
// → 502 → RED; drop the rerun_of stamp → rerunRoundStarted finds no round →
// 502 → RED.
func TestRerunReview_ClearsCoverageHold(t *testing.T) {
	gh, paths := recordingCompareClient(t, cannedCompareOneFile)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	for i := range 2 {
		c := f.rr.seedRun()
		parent, idx := f.runRow.ID, i
		c.DecomposedFrom, c.SliceIndex, c.State = &parent, &idx, run.StateSucceeded
	}
	seq := seedFailedConsolidatedRound(t, f)

	ref, err := f.s.reviewCoverageRefusal(context.Background(), f.runRow)
	if err != nil || ref == nil || ref.Code != mergeCodeReviewCoverageIncomplete {
		t.Fatalf("precondition: coverage refusal = %+v err %v, want %s", ref, err, mergeCodeReviewCoverageIncomplete)
	}

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp rerunReviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	started, seqs := startedAfter(t, f.au, f.runRow.ID, "implement_review_started", seq)
	if len(started) != 1 || resp.NewRoundSequence != seqs[0] || resp.RerunOfSequence != seq {
		t.Fatalf("new rounds = %d (%v), response %+v, want exactly one at the reported sequence re-running %d", len(started), seqs, resp, seq)
	}
	if got := started[0]; got.RerunOf != seq || got.HeadSHA != rerunHead || got.RoundOrigin != reviewRoundOriginConsolidated || got.RoundBaseSHA != "consolidated-base" || got.RedispatchOf != 0 {
		t.Errorf("re-run round = %+v, want rerun_of %d, same source, no D6 lineage", got, seq)
	}
	rows := redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested)
	if len(rows) != 1 || rows[0].Sequence >= seqs[0] {
		t.Fatalf("%s rows = %d, want 1 appended BEFORE the new round", categoryReviewRoundRerunRequested, len(rows))
	}
	var row reviewRoundRerunRequestedPayload
	if err := json.Unmarshal(rows[0].Payload, &row); err != nil || row.RerunOfSequence != seq || row.Stage != "implement" || row.HeadSHA != rerunHead || row.LandedBefore != 1 {
		t.Errorf("row = %+v (err %v), want rerun_of_sequence %d, stage implement, head %s, landed 1", row, err, seq, rerunHead)
	}
	f.au.mu.Lock()
	for _, ap := range f.au.appended {
		if ap.Category == categoryReviewRoundRerunRequested && (ap.ActorSubject == nil || *ap.ActorSubject != "github:op") {
			t.Errorf("row actor subject = %v, want github:op", ap.ActorSubject)
		}
	}
	f.au.mu.Unlock()
	if p := paths(); len(p) != 1 || !strings.HasSuffix(p[0], "/compare/consolidated-base..."+rerunHead) {
		t.Errorf("compare paths = %v, want one ComparePatch(consolidated-base, %s)", p, rerunHead)
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_reviewed", seqs[0]); n != 1 {
		t.Fatalf("verdicts on the re-run round = %d, want 1", n)
	}
	if ref, err := f.s.reviewCoverageRefusal(context.Background(), f.runRow); err != nil || ref != nil {
		t.Errorf("coverage refusal after the re-run = %+v err %v, want nil (the hold clears)", ref, err)
	}
}

// TestRerunReview_Refusals: one row per refusal. Every fixture is otherwise
// ELIGIBLE (a failed consolidated round, wired reviewer and compare), so the
// row's own check is the only thing in the path; each asserts the code, the
// reason and committed state.
func TestRerunReview_Refusals(t *testing.T) {
	gh, _ := recordingCompareClient(t, cannedCompareOneFile)
	cases := []struct {
		name       string
		opts       redispatchFixtureOpts
		seed       func(t *testing.T, f *redispatchFixture) int64
		wantCode   string
		wantReason string
	}{
		{
			name: "no round", opts: redispatchFixtureOpts{github: gh},
			seed:     func(*testing.T, *redispatchFixture) int64 { return 0 },
			wantCode: rerunCodeNoReviewRound,
		},
		{
			name: "round unsettled", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				return f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginConsolidated, "b", rerunHead))
			},
			wantCode: rerunCodeRoundInFlight, wantReason: rerunInFlightUnsettled,
		},
		{
			name: "boot re-dispatch pending", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := seedFailedConsolidatedRound(t, f)
				k := pendingRedispatchKey{runID: f.runRow.ID, stage: "implement", seq: seq}
				markRedispatchPending(k)
				t.Cleanup(func() { clearRedispatchPending(k) })
				return seq
			},
			wantCode: rerunCodeRoundInFlight, wantReason: rerunInFlightRedispatching,
		},
		{
			name: "re-run already pending", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := seedFailedConsolidatedRound(t, f)
				if !claimRerun(f.runRow.ID) {
					t.Fatal("claimRerun = false on a fresh run")
				}
				t.Cleanup(func() { releaseRerun(f.runRow.ID) })
				return seq
			},
			wantCode: rerunCodeRoundInFlight, wantReason: rerunInFlightRerunPending,
		},
		{
			name: "round has a verdict", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginConsolidated, "b", rerunHead))
				f.appendAt(t, f.implStage.ID, beforeBoot, "implement_reviewed", planreview.ImplementReviewedPayload{Verdict: planreview.VerdictReject})
				return seq
			},
			wantCode: rerunCodeRoundHasVerdict,
		},
		{
			name: "gating round", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				p := advisoryImplementStarted(reviewRoundOriginConsolidated, "b", rerunHead)
				p.Authority = planreview.AuthorityGating
				seq := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", p)
				f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "x"})
				return seq
			},
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugGatingAuthority,
		},
		{
			name: "reviewer unwired", opts: redispatchFixtureOpts{github: gh, reviewerUnwired: true},
			seed:     seedFailedConsolidatedRound,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugReviewerUnwired,
		},
		{
			name: "unknown round source", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted("", "", rerunHead))
				f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "x"})
				return seq
			},
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugUnknownRoundSource,
		},
		{
			name: "superseded by a fix-up", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := seedFailedConsolidatedRound(t, f)
				f.appendAt(t, f.implStage.ID, beforeBoot, CategoryStageFixupTriggered, map[string]any{})
				return seq
			},
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugSupersededByFixup,
		},
		{
			name: "implement stage terminal", opts: redispatchFixtureOpts{github: gh, implStageState: run.StageStateFailed},
			seed:     seedFailedConsolidatedRound,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugImplementStageTerminal,
		},
		{
			name: "advanced past review", opts: redispatchFixtureOpts{github: gh, reviewStageState: run.StageStateSucceeded},
			seed:     seedFailedConsolidatedRound,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugAdvancedPastReview,
		},
		{
			name: "forge compare unavailable", opts: redispatchFixtureOpts{},
			seed:     seedFailedConsolidatedRound,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugForgeCompareUnavail,
		},
		{
			name: "trace bundle unavailable", opts: redispatchFixtureOpts{github: gh},
			seed: func(t *testing.T, f *redispatchFixture) int64 {
				seq := seedTraceImplementRound(t, f)
				f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "x"})
				return seq
			},
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugTraceBundleUnavail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedispatchFixture(t, tc.opts)
			seq := tc.seed(t, f)
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", rec.Code, rec.Body.String())
			}
			code, details := rerunErr(t, rec)
			if code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
			if tc.wantReason != "" && details["reason"] != tc.wantReason {
				t.Errorf("reason = %v, want %q", details["reason"], tc.wantReason)
			}
			assertNothingRerun(t, f, seq)
		})
	}
}

// TestRerunReview_Auth: anonymous, a run-bound agent token, a delegated
// operator-agent token and a token without write:runs are refused before any
// read or write.
func TestRerunReview_Auth(t *testing.T) {
	gh, _ := recordingCompareClient(t, cannedCompareOneFile)
	cases := []struct {
		name     string
		id       Identity
		status   int
		wantCode string
	}{
		{"anonymous", Identity{Subject: "anonymous"}, http.StatusUnauthorized, "authentication_required"},
		{"run-bound agent token", Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: uuid.NewString(), Scopes: []string{"write:runs"}}, http.StatusForbidden, "run_token_forbidden"},
		{"operator-agent token", Identity{Subject: operatorrole.TokenSubjectPrefix + uuid.NewString(), TokenID: uuid.NewString(), Scopes: []string{"write:runs"}}, http.StatusForbidden, "operator_agent_forbidden"},
		{"missing scope", Identity{Subject: "github:op", TokenID: uuid.NewString(), Scopes: []string{"read:runs"}}, http.StatusForbidden, "insufficient_scope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
			seq := seedFailedConsolidatedRound(t, f)
			rec := postRerun(t, f.s, f.runRow.ID.String(), tc.id)
			f.s.waitBackgroundReviews()
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d:\n%s", rec.Code, tc.status, rec.Body.String())
			}
			if code, _ := rerunErr(t, rec); code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
			assertNothingRerun(t, f, seq)
		})
	}
}

// TestRerunReview_RequestErrors: a malformed run id, an unknown run, unwired
// repositories and a failed state read are refused without writing.
func TestRerunReview_RequestErrors(t *testing.T) {
	gh, _ := recordingCompareClient(t, cannedCompareOneFile)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seq := seedFailedConsolidatedRound(t, f)

	if rec := postRerun(t, f.s, "not-a-uuid", rerunOperator()); rec.Code != http.StatusBadRequest {
		t.Errorf("bad run id status = %d, want 400", rec.Code)
	}
	if rec := postRerun(t, f.s, uuid.NewString(), rerunOperator()); rec.Code != http.StatusNotFound {
		t.Errorf("unknown run status = %d, want 404", rec.Code)
	}
	bare := New(Config{Addr: "127.0.0.1:0"})
	if rec := postRerun(t, bare, f.runRow.ID.String(), rerunOperator()); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured status = %d, want 503", rec.Code)
	}
	for _, cat := range []string{"implement_review_started", "implement_review_failed", "implement_reviewed", CategoryStageFixupTriggered} {
		t.Run("read error "+cat, func(t *testing.T) {
			f.au.mu.Lock()
			f.au.listByCategoryErrCategory = cat
			f.au.mu.Unlock()
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.au.mu.Lock()
			f.au.listByCategoryErrCategory = ""
			f.au.mu.Unlock()
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
			}
			if code, _ := rerunErr(t, rec); code != rerunCodeCheckFailed {
				t.Errorf("code = %q, want %q", code, rerunCodeCheckFailed)
			}
		})
	}
	assertNothingRerun(t, f, seq)
}

// TestRerunReview_AuditAppendFailsDispatchesNothing: the request row is the
// record; without it nothing is dispatched.
//
// COUNTERFACTUAL: ignore the append error → the compare runs and a new round
// starts → RED.
func TestRerunReview_AuditAppendFailsDispatchesNothing(t *testing.T) {
	gh, paths := recordingCompareClient(t, cannedCompareOneFile)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seq := seedFailedConsolidatedRound(t, f)
	f.au.mu.Lock()
	f.au.appendErr = io.ErrClosedPipe
	f.au.mu.Unlock()
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	f.au.mu.Lock()
	f.au.appendErr = nil
	f.au.mu.Unlock()
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
	}
	if code, _ := rerunErr(t, rec); code != rerunCodeAuditFailed {
		t.Errorf("code = %q, want %q", code, rerunCodeAuditFailed)
	}
	if p := paths(); len(p) != 0 {
		t.Errorf("compare calls = %v, want none", p)
	}
	assertNothingRerun(t, f, seq)
}

// TestRerunReview_RebuildFailureIs502: the round is eligible and recorded, but
// the compare fails, so no round starts: 502 naming compare_failed, the
// request row stands, no new round.
//
// COUNTERFACTUAL: answer 200 without reading back a started round → RED.
func TestRerunReview_RebuildFailureIs502(t *testing.T) {
	gh, _ := recordingCompareClient(t, "not json")
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seq := seedFailedConsolidatedRound(t, f)
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
	}
	code, details := rerunErr(t, rec)
	if code != rerunCodeNotStarted || details["reason"] != redispatchSlugCompareFailed {
		t.Errorf("error = %s %v, want %s reason %s", code, details, rerunCodeNotStarted, redispatchSlugCompareFailed)
	}
	if n := len(redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested)); n != 1 {
		t.Errorf("%s rows = %d, want 1 (recorded before the rebuild)", categoryReviewRoundRerunRequested, n)
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", seq); n != 0 {
		t.Errorf("new rounds = %d, want 0", n)
	}
	if rerunPendingForTest(f.runRow.ID) {
		t.Error("the run is still claimed after the handler returned")
	}
}

func rerunPendingForTest(runID uuid.UUID) bool {
	pendingRerunMu.Lock()
	defer pendingRerunMu.Unlock()
	_, ok := pendingReruns[runID]
	return ok
}

// blockingCompareClient serves the canned compare body only after release is
// closed, signalling entered on each compare request.
func blockingCompareClient(t *testing.T) (*githubclient.Client, chan struct{}, chan struct{}) {
	t.Helper()
	release, entered := make(chan struct{}), make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(r.URL.Path, "/compare/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, cannedCompareOneFile)
	}))
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL, Tokens: &fakeTokenProvider{tok: "ghs_t"},
		HTTP: &http.Client{Timeout: timescale.D(10 * time.Second)}, AppJWT: func() (string, error) { return "ghs_jwt", nil },
	}, release, entered
}

// TestRerunReview_ConcurrentPOSTsStartOneRound: the first POST blocks in its
// compare; a second POST for the same run is refused review_round_in_flight
// (rerun_pending) without a request row; exactly one new round starts.
//
// COUNTERFACTUAL: drop the claimRerun refusal → the second POST also records
// a request row and reaches the compare → RED.
func TestRerunReview_ConcurrentPOSTsStartOneRound(t *testing.T) {
	gh, release, entered := blockingCompareClient(t)
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seq := seedFailedConsolidatedRound(t, f)
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postRerun(t, f.s, f.runRow.ID.String(), rerunOperator()) }()
	select {
	case <-entered:
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("the first re-run never reached its compare")
	}
	second := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	if second.Code != http.StatusConflict {
		t.Fatalf("second status = %d, want 409:\n%s", second.Code, second.Body.String())
	}
	if code, details := rerunErr(t, second); code != rerunCodeRoundInFlight || details["reason"] != rerunInFlightRerunPending {
		t.Errorf("second error = %s %v, want %s reason %s", code, details, rerunCodeRoundInFlight, rerunInFlightRerunPending)
	}
	once.Do(func() { close(release) })
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-first:
	case <-time.After(timescale.D(10 * time.Second)):
		t.Fatal("the first re-run did not finish")
	}
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", seq); n != 1 {
		t.Errorf("new rounds = %d, want exactly 1", n)
	}
	if n := len(redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested)); n != 1 {
		t.Errorf("%s rows = %d, want 1", categoryReviewRoundRerunRequested, n)
	}
	if len(entered) != 0 {
		t.Errorf("further compare calls = %d, want 0", len(entered))
	}
}

// TestReviewStartedPayload_RerunOfWireShape pins rerun_of's omit-when-unset
// and legacy-decode behaviour (approval condition 1: pinned here rather than
// in planreview/review_test.go).
func TestReviewStartedPayload_RerunOfWireShape(t *testing.T) {
	b, err := json.Marshal(planreview.ReviewStartedPayload{ConfiguredAgents: 1, Authority: planreview.AuthorityAdvisory})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "rerun_of") {
		t.Errorf("unset rerun_of serialized: %s", b)
	}
	var legacy planreview.ReviewStartedPayload
	if err := json.Unmarshal([]byte(`{"configured_agents":1,"authority":"advisory","head_sha":"h","redispatch_of":3,"redispatch_depth":1}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.RerunOf != 0 || legacy.RedispatchOf != 3 {
		t.Errorf("legacy decode = %+v, want rerun_of 0, redispatch_of 3", legacy)
	}
	var set planreview.ReviewStartedPayload
	if err := json.Unmarshal([]byte(`{"configured_agents":1,"rerun_of":17}`), &set); err != nil || set.RerunOf != 17 {
		t.Errorf("rerun_of decode = %+v err %v, want 17", set, err)
	}
}

// TestReviewRerunMarker_Reachability is the re-run marker's reachability guard:
// its key is referenced only by its setter and reader, and the setter only by
// the operator verb's dispatch. It also asserts the ADR-091 D6 table is still
// satisfied, so the new path did not route through the D6 marker.
//
// COUNTERFACTUAL: plant a withReviewRerun call in any other declaration → RED.
func TestReviewRerunMarker_Reachability(t *testing.T) {
	files := parseServerProductionFiles(t)
	for name, want := range map[string][]string{
		"reviewRerunCtxKey": {"review_round_context.go:reviewRerunFrom", "review_round_context.go:withReviewRerun"},
		"withReviewRerun":   {"review_rerun.go:handleRerunReview"},
	} {
		if got := refSites(files, name); !slices.Equal(got, want) {
			t.Errorf("%s referenced at %v, want exactly %v (the re-run marker is set only by the operator verb, #4219)", name, got, want)
		}
	}
	planted := plantFile(t, files, "planted_handler.go", plantedHandler(`_ = withReviewRerun(r.Context(), reviewRerun{Of: 1})`))
	if got := refSites(planted, "withReviewRerun"); len(got) != 2 {
		t.Errorf("planted setter call not observed: %v", got)
	}
	if v := d6Violations(files); len(v) != 0 {
		t.Errorf("ADR-091 D6 guard violations after #4219:\n%s", strings.Join(v, "\n"))
	}
}

// --- First consolidated round (#4282) ----------------------------------------

// specRerunGatingImplement: a 1-agent implement reviewer with no human
// reviewer, so its authority derives to gating (ADR-027).
var specRerunGatingImplement = []byte(`version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        reviewers:
          agent: 1
          human: 0
`)

// specRerunFanInAdvisory declares a verify command (so ADR-090 D5 applies to a
// fan-in head) and an ADVISORY 1-agent implement reviewer.
var specRerunFanInAdvisory = []byte(`version: "0.5"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
          verify:
            command: "scripts/test verify"
            timeout: "5m"
        reviewers:
          agent: 1
          human: 1
`)

// seedFirstRoundParent makes f's run the #4282 shape: a decomposed parent with
// two succeeded slices, its consolidated PR open, its approved plan stored (the
// implement review renders it), and NO implement round. It wires a
// Static("main") default-branch source (#4660) so the round's compare base
// resolves; a test that exercises the resolution itself overwrites
// f.s.cfg.DefaultBranch after seeding.
func seedFirstRoundParent(t *testing.T, f *redispatchFixture) {
	t.Helper()
	f.s.cfg.DefaultBranch = defaultbranch.Static("main")
	f.seedPlanArtifact(t, validPlanBytes(t), "approved-plan", true)
	for i := range 2 {
		c := f.rr.seedRun()
		parent, idx := f.runRow.ID, i
		c.DecomposedFrom, c.SliceIndex, c.State = &parent, &idx, run.StateSucceeded
	}
	pr := "https://github.com/kuhlman-labs/example/pull/9"
	f.runRow.PullRequestURL = &pr
}

// firstRoundRows decodes the run's review_round_rerun_requested payloads.
func firstRoundRows(t *testing.T, f *redispatchFixture) ([]reviewRoundRerunRequestedPayload, []int64) {
	t.Helper()
	var out []reviewRoundRerunRequestedPayload
	var seqs []int64
	for _, e := range redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested) {
		var p reviewRoundRerunRequestedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode %s: %v", categoryReviewRoundRerunRequested, err)
		}
		out = append(out, p)
		seqs = append(seqs, e.Sequence)
	}
	return out, seqs
}

// TestRerunReview_FirstConsolidatedRound: a decomposed parent whose
// consolidated dispatch never started a round is held by the coverage hold,
// whose next_step is now the re-run verb; the verb records the request
// (first_round, rerun_of_sequence 0), runs the consolidated round body
// synchronously over ComparePatch(<resolved default branch>, <consolidated
// branch>), the reviewer returns a verdict, and the hold clears. The trunk arm
// runs a non-Fishhawk acme/widgets repository through the PRODUCTION resolver
// over a getter reporting trunk (#4660, ADR-110 3(a)).
//
// Drift-check fixture state (approval condition C2): newRedispatchFixture
// wires no ConcernRepo, so permissionDriftRunnable is false and the drift
// check (which makes its own ComparePatch) is skipped — exactly one compare is
// therefore the round's own.
//
// COUNTERFACTUAL: restore the old `!ok → 409 no_review_round` for a parent in
// handleRerunReview → 409 → RED.
func TestRerunReview_FirstConsolidatedRound(t *testing.T) {
	for _, tc := range []struct {
		name, repo, wantBase string
		// forgeBranch, when set, wires the production resolver over a getter
		// reporting it; otherwise a Static(wantBase) source.
		forgeBranch string
	}{
		{name: "static default branch", wantBase: "main"},
		{name: "forge default branch trunk", repo: "acme/widgets", forgeBranch: "trunk", wantBase: "trunk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh, paths := recordingCompareClient(t, cannedCompareOneFile)
			f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
			if tc.repo != "" {
				f.runRow.Repo = tc.repo
			}
			seedFirstRoundParent(t, f)
			var getter *repoGetterFake
			if tc.forgeBranch != "" {
				getter = &repoGetterFake{branch: tc.forgeBranch}
				f.s.cfg.DefaultBranch = defaultbranch.New(getter)
			} else {
				f.s.cfg.DefaultBranch = defaultbranch.Static(tc.wantBase)
			}

			ref, err := f.s.reviewCoverageRefusal(context.Background(), f.runRow)
			if err != nil || ref == nil || ref.Details["next_step"] != reviewCoverageNextRerun {
				t.Fatalf("precondition: coverage refusal = %+v err %v, want a hold naming %s", ref, err, reviewCoverageNextRerun)
			}

			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", rec.Code, rec.Body.String())
			}
			var resp rerunReviewResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			started, seqs := startedAfter(t, f.au, f.runRow.ID, "implement_review_started", 0)
			if len(started) != 1 || resp.RerunOfSequence != 0 || resp.NewRoundSequence != seqs[0] ||
				resp.StageID != f.implStage.ID.String() || resp.ConfiguredAgents != 1 {
				t.Fatalf("rounds = %d (%v), response %+v, want exactly one at the reported sequence, rerun_of_sequence 0", len(started), seqs, resp)
			}
			if got := started[0]; got.RoundOrigin != reviewRoundOriginConsolidated || got.RoundBaseSHA != tc.wantBase ||
				got.HeadSHA != fanInHead || got.RerunOf != 0 || got.RedispatchOf != 0 {
				t.Errorf("first round = %+v, want consolidated origin, base %s, head %s, no rerun_of, no D6 lineage", got, tc.wantBase, fanInHead)
			}
			rows, rowSeqs := firstRoundRows(t, f)
			if len(rows) != 1 || rowSeqs[0] >= seqs[0] {
				t.Fatalf("%s rows = %d, want 1 appended BEFORE the round", categoryReviewRoundRerunRequested, len(rows))
			}
			if row := rows[0]; !row.FirstRound || row.RerunOfSequence != 0 || row.Stage != "implement" ||
				row.StageID != f.implStage.ID.String() || row.Authority != planreview.AuthorityAdvisory ||
				row.RoundOrigin != reviewRoundOriginConsolidated || row.ConfiguredAgents != 1 {
				t.Errorf("row = %+v, want first_round, rerun_of_sequence 0, implement, advisory, consolidated", row)
			}
			f.au.mu.Lock()
			for _, ap := range f.au.appended {
				if ap.Category == categoryReviewRoundRerunRequested && (ap.ActorSubject == nil || *ap.ActorSubject != "github:op") {
					t.Errorf("row actor subject = %v, want github:op", ap.ActorSubject)
				}
			}
			f.au.mu.Unlock()
			want := "/compare/" + tc.wantBase + "..." + orchestrator.ConsolidatedBranch(f.runRow.ID)
			if p := paths(); len(p) != 1 || !strings.HasSuffix(p[0], want) {
				t.Errorf("compare paths = %v, want exactly one ending %s (drift check skipped: no ConcernRepo)", p, want)
			}
			if n := countAfter(t, f.au, f.runRow.ID, "implement_reviewed", seqs[0]); n != 1 {
				t.Fatalf("verdicts on the first round = %d, want 1", n)
			}
			if ref, err := f.s.reviewCoverageRefusal(context.Background(), f.runRow); err != nil || ref != nil {
				t.Errorf("coverage refusal after the first round = %+v err %v, want nil (the hold clears)", ref, err)
			}
			if getter != nil {
				if c := getter.calls(); len(c) != 1 || c[0].String() != tc.repo {
					t.Errorf("forge default-branch reads = %v, want exactly one for %s", c, tc.repo)
				}
			}
		})
	}
}

// TestRerunReview_FirstRoundDefaultBranchUnresolved (#4660): an otherwise
// ELIGIBLE decomposed parent whose forge default branch cannot be resolved is
// refused 409 review_rerun_ineligible, reason default_branch_unresolved, with
// the named resolver reason — and the refusal is WRITE-FREE: the resolution
// runs AHEAD of the review_round_rerun_requested append, so the audit repo is
// read back and must hold no such row, no round, and no compare call.
//
// COUNTERFACTUAL (CF-A8): move the resolution back below the AppendChained →
// assertNothingRerun reads a review_round_rerun_requested row → RED.
func TestRerunReview_FirstRoundDefaultBranchUnresolved(t *testing.T) {
	cases := []struct {
		name       string
		source     defaultbranch.Source
		wantReason defaultbranch.Reason
	}{
		{"nil resolver", nil, defaultbranch.ReasonResolverUnconfigured},
		{"forge forbidden", defaultbranch.New(&repoGetterFake{err: forge.ErrForbidden}), defaultbranch.ReasonForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh, paths := recordingCompareClient(t, cannedCompareOneFile)
			f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
			f.runRow.Repo = "acme/widgets"
			seedFirstRoundParent(t, f)
			f.s.cfg.DefaultBranch = tc.source
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", rec.Code, rec.Body.String())
			}
			code, details := rerunErr(t, rec)
			if code != rerunCodeIneligible || details["reason"] != rerunSlugDefaultBranchUnresolved ||
				details["default_branch_unresolved_reason"] != string(tc.wantReason) ||
				details["stage_id"] != f.implStage.ID.String() {
				t.Errorf("error = %s %v, want %s reason %s default_branch_unresolved_reason %s on the parent implement stage",
					code, details, rerunCodeIneligible, rerunSlugDefaultBranchUnresolved, tc.wantReason)
			}
			if !strings.Contains(rec.Body.String(), "retry once the read recovers") {
				t.Errorf("message does not carry the default-branch hint:\n%s", rec.Body.String())
			}
			assertNothingRerun(t, f, 0)
			if p := paths(); len(p) != 0 {
				t.Errorf("compare calls = %v, want none", p)
			}
		})
	}
}

// TestRerunReview_FirstRoundRefusals: one arm per first-round refusal. Every
// fixture is otherwise ELIGIBLE (a decomposed parent with succeeded slices, an
// open consolidated PR, a wired advisory reviewer and compare), so the arm's
// own check is the only one in the path. Each reads COMMITTED state: no
// review_round_rerun_requested row, no implement_review_started, and no
// compare call.
//
// COUNTERFACTUALS (shared mechanism): every rung sits before the audit append,
// so deleting an arm's check lets the handler reach the append and the arm's
// committed-state read goes RED. no_agent_reviewers precedes the authority
// rung and that rung refuses only AuthorityGating, so deleting
// no_agent_reviewers (zero agents resolve to AuthorityGateless) reaches the
// WRITE rather than another refusal (approval condition C6); the arm still
// asserts reason == no_agent_reviewers. Deleting the no-implement-stage or the
// forge rung panics on the nil stage / comparer instead — also RED.
func TestRerunReview_FirstRoundRefusals(t *testing.T) {
	cases := []struct {
		name       string
		opts       redispatchFixtureOpts
		seed       func(t *testing.T, f *redispatchFixture)
		wantCode   string
		wantReason string
		wantInMsg  string
		// noForge leaves the compare client unwired.
		noForge bool
	}{
		{
			name: "ordinary run with no children",
			seed: func(t *testing.T, f *redispatchFixture) {
				pr := "https://github.com/kuhlman-labs/example/pull/9"
				f.runRow.PullRequestURL = &pr
			},
			wantCode: rerunCodeNoReviewRound,
		},
		{
			name: "child run",
			seed: func(t *testing.T, f *redispatchFixture) {
				// Children are seeded under it too, so the DecomposedFrom
				// test is the ONLY thing that refuses.
				seedFirstRoundParent(t, f)
				grand := uuid.New()
				f.runRow.DecomposedFrom = &grand
			},
			wantCode: rerunCodeNoReviewRound,
		},
		{
			name: "reviewer unwired", opts: redispatchFixtureOpts{reviewerUnwired: true},
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugReviewerUnwired, wantInMsg: "restore the reviewer backend",
		},
		{
			name: "no agent reviewers", opts: redispatchFixtureOpts{spec: specRedispatchNoReviewers},
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: rerunSlugNoAgentReviewers,
		},
		{
			name: "gating authority", opts: redispatchFixtureOpts{spec: specRerunGatingImplement},
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugGatingAuthority, wantInMsg: "fishhawk_rebase_run_branch",
		},
		{
			name: "consolidated PR not open",
			seed: func(t *testing.T, f *redispatchFixture) {
				seedFirstRoundParent(t, f)
				f.runRow.PullRequestURL = nil
			},
			wantCode: rerunCodeIneligible, wantReason: rerunSlugConsolidatedDue, wantInMsg: "fishhawk_await_review",
		},
		{
			name: "no parent implement stage",
			seed: func(t *testing.T, f *redispatchFixture) {
				seedFirstRoundParent(t, f)
				f.implStage.Type = run.StageTypeReview
			},
			wantCode: rerunCodeIneligible, wantReason: rerunSlugConsolidatedDue,
		},
		{
			name: "implement stage terminal", opts: redispatchFixtureOpts{implStageState: run.StageStateFailed},
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugImplementStageTerminal,
		},
		{
			name: "advanced past review", opts: redispatchFixtureOpts{reviewStageState: run.StageStateSucceeded},
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugAdvancedPastReview,
		},
		{
			name: "forge compare unavailable", noForge: true,
			seed:     seedFirstRoundParent,
			wantCode: rerunCodeIneligible, wantReason: redispatchSlugForgeCompareUnavail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh, paths := recordingCompareClient(t, cannedCompareOneFile)
			opts := tc.opts
			if !tc.noForge {
				opts.github = gh
			}
			f := newRedispatchFixture(t, opts)
			tc.seed(t, f)
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409:\n%s", rec.Code, rec.Body.String())
			}
			code, details := rerunErr(t, rec)
			if code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
			if tc.wantReason != "" && details["reason"] != tc.wantReason {
				t.Errorf("reason = %v, want %q", details["reason"], tc.wantReason)
			}
			if tc.wantInMsg != "" && !strings.Contains(rec.Body.String(), tc.wantInMsg) {
				t.Errorf("message does not name %s:\n%s", tc.wantInMsg, rec.Body.String())
			}
			assertNothingRerun(t, f, 0)
			if p := paths(); len(p) != 0 {
				t.Errorf("compare calls = %v, want none", p)
			}
		})
	}
}

// TestRerunReview_FirstRoundCompareFailureIs502: an eligible parent whose
// compare fails: the request row stands (first_round), no round starts, and the
// 502 names compare_failed.
//
// COUNTERFACTUAL: make runConsolidatedReviewRound return "" on a compare error
// → the reason becomes round_not_started → RED.
func TestRerunReview_FirstRoundCompareFailureIs502(t *testing.T) {
	gh, _ := recordingCompareClient(t, "not json")
	f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
	seedFirstRoundParent(t, f)
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
	}
	code, details := rerunErr(t, rec)
	if code != rerunCodeNotStarted || details["reason"] != redispatchSlugCompareFailed || details["stage_id"] != f.implStage.ID.String() {
		t.Errorf("error = %s %v, want %s reason %s on the parent implement stage", code, details, rerunCodeNotStarted, redispatchSlugCompareFailed)
	}
	if rows, _ := firstRoundRows(t, f); len(rows) != 1 || !rows[0].FirstRound {
		t.Errorf("%s rows = %+v, want 1 first_round row (recorded before the compare)", categoryReviewRoundRerunRequested, rows)
	}
	if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", 0); n != 0 {
		t.Errorf("rounds = %d, want 0", n)
	}
	if rerunPendingForTest(f.runRow.ID) {
		t.Error("the run is still claimed after the handler returned")
	}
}

// TestRerunReview_FirstRoundFanInHoldIs502: the verb runs the SAME round body,
// so ADR-090 D5 holds it exactly as it holds the orchestrator's dispatch. The
// spec declares a verify command and the run carries a fan-in integration row,
// so the compare head (headsha1) classifies fan_in; its merge-candidate state
// is seeded per arm. The hold is the only thing between the compare and
// runImplementReviews. Each arm: 502 fanin_verify_held with
// details.merge_candidate_state and the arm's remedy, the request row present,
// no implement round, and no new merge-candidate trigger.
//
// COUNTERFACTUAL: drop the hold call from runConsolidatedReviewRound → the
// round dispatches and the response is 200 → RED (the verb cannot bypass D5).
func TestRerunReview_FirstRoundFanInHoldIs502(t *testing.T) {
	cases := []struct {
		name      string
		seed      func(t *testing.T, f *redispatchFixture)
		wantState string
		wantInMsg string
	}{
		{
			name: "failed",
			seed: func(t *testing.T, f *redispatchFixture) {
				seedRerunMergeCandidateTrigger(t, f)
				f.appendAt(t, f.implStage.ID, beforeBoot, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
					HeadSHA: fanInHead, Cause: mergeCandidateCauseFanIn, VerifyCommand: "scripts/test verify",
					Result: mergeCandidateResultFailed, OutputTail: "x", OutputUntrusted: true,
				})
			},
			wantState: mergeCandidateStateFailed, wantInMsg: "rerun_failed_verify:true",
		},
		{
			name:      "in_flight",
			seed:      seedRerunMergeCandidateTrigger,
			wantState: mergeCandidateStateInFlight, wantInMsg: "await its report",
		},
		{
			name: "unverified",
			// A running implement stage cannot be reopened by D5.
			seed:      func(*testing.T, *redispatchFixture) {},
			wantState: mergeCandidateStateUnverified, wantInMsg: "plain confirmed",
		},
		{
			name: "unreadable",
			seed: func(t *testing.T, f *redispatchFixture) {
				// The classifier's first read fails, so the hold fails
				// closed AND the verb's re-read cannot name a state.
				f.au.mu.Lock()
				f.au.listByCategoryErrCategory = CategoryBranchRebased
				f.au.mu.Unlock()
			},
			wantState: rerunMergeCandidateUnreadable, wantInMsg: "retry the read",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh, _ := recordingCompareClient(t, cannedCompareOneFile)
			f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh, spec: specRerunFanInAdvisory})
			seedFirstRoundParent(t, f)
			f.appendAt(t, f.implStage.ID, beforeBoot, auditcomplete.CategoryIntegrationCommitRecorded,
				map[string]any{"integration_commit_shas": []string{"integ1"}})
			tc.seed(t, f)
			triggersBefore := len(redispatchEntries(t, f.au, f.runRow.ID, CategoryStageMergeCandidateVerifyTriggered))

			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			f.au.mu.Lock()
			f.au.listByCategoryErrCategory = ""
			f.au.mu.Unlock()
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
			}
			code, details := rerunErr(t, rec)
			if code != rerunCodeNotStarted || details["reason"] != consolidatedRoundSlugFanInVerifyHeld ||
				details["merge_candidate_state"] != tc.wantState {
				t.Errorf("error = %s %v, want %s reason %s merge_candidate_state %s",
					code, details, rerunCodeNotStarted, consolidatedRoundSlugFanInVerifyHeld, tc.wantState)
			}
			if !strings.Contains(rec.Body.String(), tc.wantInMsg) {
				t.Errorf("message does not name %q:\n%s", tc.wantInMsg, rec.Body.String())
			}
			if tc.name == "failed" {
				for _, part := range []string{"infrastructure", "reason", "fishhawk_fixup_stage", "non-agent operator credential", "operator_concern", "budget"} {
					if !strings.Contains(rec.Body.String(), part) {
						t.Errorf("missing %s: %s", part, rec.Body)
					}
				}
			}
			if rows, _ := firstRoundRows(t, f); len(rows) != 1 {
				t.Errorf("%s rows = %d, want 1", categoryReviewRoundRerunRequested, len(rows))
			}
			if n := countAfter(t, f.au, f.runRow.ID, "implement_review_started", 0); n != 0 {
				t.Errorf("rounds = %d, want 0 (held by D5)", n)
			}
			if n := len(redispatchEntries(t, f.au, f.runRow.ID, CategoryStageMergeCandidateVerifyTriggered)); n != triggersBefore {
				t.Errorf("merge-candidate triggers = %d, want %d (nothing started)", n, triggersBefore)
			}
		})
	}
}

// seedRerunMergeCandidateTrigger seeds a live fan-in merge-candidate trigger
// for fanInHead on the parent implement stage.
func seedRerunMergeCandidateTrigger(t *testing.T, f *redispatchFixture) {
	t.Helper()
	f.appendAt(t, f.implStage.ID, beforeBoot, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
		Branch: orchestrator.ConsolidatedBranch(f.runRow.ID), BaseRef: "main", ExpectedHeadSHA: fanInHead,
		Cause: mergeCandidateCauseFanIn, VerifyCommand: "scripts/test verify",
		PriorState: string(run.StageStateSucceeded),
	})
}

// rerunStageListErrRepo fails ListStagesForRun and reads through otherwise.
type rerunStageListErrRepo struct{ *orchestratorRepo }

func (rerunStageListErrRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, errors.New("stage list down")
}

// startedReadCountingAudit fails every implement_review_started read after
// the first, so the handler's entry read succeeds and its post-dispatch
// re-read fails.
type startedReadCountingAudit struct {
	*auditFake
	mu    sync.Mutex
	reads int
}

func (a *startedReadCountingAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == "implement_review_started" {
		a.mu.Lock()
		a.reads++
		n := a.reads
		a.mu.Unlock()
		if n > 1 {
			return nil, errors.New("implement_review_started read down")
		}
	}
	return a.auditFake.ListForRunByCategory(ctx, runID, category)
}

// TestRerunReview_FirstRoundReadAndAppendErrors: the first-round path's
// fail-closed branches. A children-list or stage-list read error is a 500
// before any write; an append failure is a 500 with no compare; a failed
// post-dispatch re-read is a 500 (the row stands, the round's fate unread).
func TestRerunReview_FirstRoundReadAndAppendErrors(t *testing.T) {
	t.Run("invalid_spec", func(t *testing.T) {
		gh, paths := recordingCompareClient(t, cannedCompareOneFile)
		f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh, spec: []byte("invalid")})
		seedFirstRoundParent(t, f)
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		if code, _ := rerunErr(t, rec); rec.Code != 500 || code != rerunCodeCheckFailed || len(paths()) != 0 {
			t.Fatalf("want unreadable declaration before compare, got %d %s", rec.Code, rec.Body)
		}
		assertNothingRerun(t, f, 0)
	})
	t.Run("children list", func(t *testing.T) {
		gh, paths := recordingCompareClient(t, cannedCompareOneFile)
		f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
		seedFirstRoundParent(t, f)
		f.rr.mu.Lock()
		f.rr.listRunsErr = errors.New("list runs down")
		f.rr.mu.Unlock()
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
		}
		if code, _ := rerunErr(t, rec); code != rerunCodeCheckFailed {
			t.Errorf("code = %q, want %q", code, rerunCodeCheckFailed)
		}
		assertNothingRerun(t, f, 0)
		if p := paths(); len(p) != 0 {
			t.Errorf("compare calls = %v, want none", p)
		}
	})
	t.Run("stage list", func(t *testing.T) {
		gh, paths := recordingCompareClient(t, cannedCompareOneFile)
		f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
		seedFirstRoundParent(t, f)
		f.s.cfg.RunRepo = rerunStageListErrRepo{f.rr}
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
		}
		if code, _ := rerunErr(t, rec); code != rerunCodeCheckFailed {
			t.Errorf("code = %q, want %q", code, rerunCodeCheckFailed)
		}
		assertNothingRerun(t, f, 0)
		if p := paths(); len(p) != 0 {
			t.Errorf("compare calls = %v, want none", p)
		}
	})
	t.Run("append", func(t *testing.T) {
		gh, paths := recordingCompareClient(t, cannedCompareOneFile)
		f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
		seedFirstRoundParent(t, f)
		f.au.mu.Lock()
		f.au.appendErr = io.ErrClosedPipe
		f.au.mu.Unlock()
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		f.au.mu.Lock()
		f.au.appendErr = nil
		f.au.mu.Unlock()
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
		}
		if code, _ := rerunErr(t, rec); code != rerunCodeAuditFailed {
			t.Errorf("code = %q, want %q", code, rerunCodeAuditFailed)
		}
		if p := paths(); len(p) != 0 {
			t.Errorf("compare calls = %v, want none (nothing dispatched without the record)", p)
		}
		assertNothingRerun(t, f, 0)
	})
	t.Run("post-dispatch re-read", func(t *testing.T) {
		gh, paths := recordingCompareClient(t, cannedCompareOneFile)
		f := newRedispatchFixture(t, redispatchFixtureOpts{github: gh})
		seedFirstRoundParent(t, f)
		f.s.cfg.AuditRepo = &startedReadCountingAudit{auditFake: f.au}
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
		}
		if code, _ := rerunErr(t, rec); code != rerunCodeCheckFailed {
			t.Errorf("code = %q, want %q", code, rerunCodeCheckFailed)
		}
		if rows, _ := firstRoundRows(t, f); len(rows) != 1 {
			t.Errorf("%s rows = %d, want 1 (recorded before the dispatch)", categoryReviewRoundRerunRequested, len(rows))
		}
		if p := paths(); len(p) != 1 {
			t.Errorf("compare calls = %v, want 1 (the round body ran)", p)
		}
	})
}

// ---- Conflict-head arm (#4795) ----

const (
	conflictArmPreHead   = "premergehead0"
	conflictArmMergeHead = "mergehead1"
	conflictArmFullDiff  = `{"total_commits":1,"commits":[{"sha":"mergehead1"}],"files":[{"filename":"backend/x.go","status":"modified","changes":2,"patch":"@@ -1 +1 @@\n-a\n+FULL-DIFF-HUNK"}]}`
)

// newConflictArmFixture is an ELIGIBLE conflict-head fixture minus its
// conflict rows: a wired compare answering FULL-DIFF-HUNK (unless noForge) and
// an approved plan. It returns the compare-call recorder.
func newConflictArmFixture(t *testing.T, opts redispatchFixtureOpts, noForge bool) (*redispatchFixture, func() []string) {
	t.Helper()
	gh, paths := recordingCompareClient(t, conflictArmFullDiff)
	if !noForge {
		opts.github = gh
	}
	f := newRedispatchFixture(t, opts)
	f.seedPlanArtifact(t, validPlanBytes(t), "approved-plan", true)
	return f, paths
}

func seedConflictArmTrigger(t *testing.T, f *redispatchFixture) int64 {
	t.Helper()
	return f.appendAt(t, f.implStage.ID, beforeBoot, CategoryStageConflictResolutionTriggered, map[string]any{
		"branch": "fishhawk/run-1", "base_ref": "main", "expected_head_sha": conflictArmPreHead, "pass": 1,
	})
}

// seedConflictArmPushed appends the conflict_resolution_pushed row C; extra
// keys (a summary) are merged in.
func seedConflictArmPushed(t *testing.T, f *redispatchFixture, extra map[string]any) int64 {
	t.Helper()
	p := map[string]any{
		"run_id": f.runRow.ID.String(), "stage_id": f.implStage.ID.String(), "branch": "fishhawk/run-1",
		"head_sha": conflictArmMergeHead, "base_sha": conflictArmPreHead, "files_changed_count": 1,
	}
	for k, v := range extra {
		p[k] = v
	}
	return f.appendAt(t, f.implStage.ID, beforeBoot, CategoryConflictResolutionPushed, p)
}

// seedVerdictRound seeds a settled 2-agent round at head with two verdicts.
func seedVerdictRound(t *testing.T, f *redispatchFixture, origin, head string) int64 {
	t.Helper()
	started := advisoryImplementStarted(origin, "main", head)
	started.ConfiguredAgents = 2
	seq := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", started)
	for range 2 {
		f.appendAt(t, f.implStage.ID, beforeBoot, "implement_reviewed", map[string]any{"verdict": "approve", "authority": "advisory"})
	}
	return seq
}

func decodeRerunOK(t *testing.T, rec *httptest.ResponseRecorder) rerunReviewResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp rerunReviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

func conflictArmRequestRows(t *testing.T, f *redispatchFixture) []reviewRoundRerunRequestedPayload {
	t.Helper()
	var out []reviewRoundRerunRequestedPayload
	for _, e := range redispatchEntries(t, f.au, f.runRow.ID, categoryReviewRoundRerunRequested) {
		var p reviewRoundRerunRequestedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode request row: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// TestRerunReview_ConflictHeadAfterVerdictRound is the issue case (D4): a
// 2-verdict round at the pre-merge head, then a newer code conflict row at
// the merge head. The arm starts a full-diff conflict_resolution round at the
// merge head instead of refusing review_round_has_verdict.
//
// COUNTERFACTUAL: delete the arm's call site → this fixture reaches today's
// verdict check → 409 review_round_has_verdict → RED.
func TestRerunReview_ConflictHeadAfterVerdictRound(t *testing.T) {
	f, paths := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	pre := seedVerdictRound(t, f, reviewRoundOriginTrace, conflictArmPreHead)
	seedConflictArmTrigger(t, f)
	c := seedConflictArmPushed(t, f, nil)

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	resp := decodeRerunOK(t, rec)
	if resp.RoundOrigin != reviewRoundOriginConflictResolution || resp.HeadSHA != conflictArmMergeHead || resp.RerunOfSequence != 0 || resp.RoundAlreadyStarted {
		t.Errorf("response = %+v, want origin conflict_resolution, head %s, rerun_of 0, not joined", resp, conflictArmMergeHead)
	}
	rows := conflictArmRequestRows(t, f)
	if len(rows) != 1 || rows[0].ConflictResolutionSequence != c || rows[0].SupersededRoundSequence != pre ||
		rows[0].RoundOrigin != reviewRoundOriginConflictResolution || rows[0].HeadSHA != conflictArmMergeHead || rows[0].RerunOfSequence != 0 {
		t.Fatalf("request rows = %+v, want one naming C %d superseding %d", rows, c, pre)
	}
	started, seqs := startedAfter(t, f.au, f.runRow.ID, "implement_review_started", c)
	if len(started) != 1 || seqs[0] != resp.NewRoundSequence {
		t.Fatalf("rounds after C = %d (%v), want exactly one at %d", len(started), seqs, resp.NewRoundSequence)
	}
	if got := started[0]; got.RoundOrigin != reviewRoundOriginConflictResolution || got.RoundBaseSHA != "main" || got.HeadSHA != conflictArmMergeHead || got.RerunOf != 0 {
		t.Errorf("started = %+v, want conflict_resolution main...%s with no re-run marker", got, conflictArmMergeHead)
	}
	// The reviewed diff is the full main...merge-head compare. (A second,
	// pre-existing compare is resolveStageCumulativeEval's policy read, not
	// the reviewed diff.)
	full := 0
	for _, p := range paths() {
		if strings.HasSuffix(p, "/compare/main..."+conflictArmMergeHead) {
			full++
		}
	}
	if full != 1 {
		t.Errorf("compare calls = %v, want exactly one main...%s", paths(), conflictArmMergeHead)
	}
}

// TestRerunReview_ConflictArmWithNoPriorRound: a non-decomposed run with a
// conflict row and NO started rows is reviewed.
//
// COUNTERFACTUAL: gate the arm on ok (after today's !ok branch) → the request
// reaches rerunFirstConsolidatedRound → 409 no_review_round → RED.
func TestRerunReview_ConflictArmWithNoPriorRound(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	seedConflictArmPushed(t, f, nil)
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	resp := decodeRerunOK(t, rec)
	if resp.RoundOrigin != reviewRoundOriginConflictResolution || resp.NewRoundSequence == 0 {
		t.Errorf("response = %+v, want a conflict_resolution round", resp)
	}
	if rows := conflictArmRequestRows(t, f); len(rows) != 1 || rows[0].SupersededRoundSequence != 0 {
		t.Errorf("request rows = %+v, want one with no superseded round", rows)
	}
}

// TestRerunReview_ConflictArmDecomposedParentYields is E7: a decomposed parent
// with zero rounds and a conflict row yields to rerunFirstConsolidatedRound,
// which starts the CONSOLIDATED round, never a conflict_resolution one.
//
// COUNTERFACTUAL: delete the decomposed-parent yield → the arm fires →
// response and started row carry conflict_resolution → RED.
func TestRerunReview_ConflictArmDecomposedParentYields(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedFirstRoundParent(t, f)
	seedConflictArmTrigger(t, f)
	seedConflictArmPushed(t, f, nil)
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	resp := decodeRerunOK(t, rec)
	if resp.RoundOrigin != "" {
		t.Errorf("response round_origin = %q, want absent (first consolidated round)", resp.RoundOrigin)
	}
	started, _ := startedAfter(t, f.au, f.runRow.ID, "implement_review_started", 0)
	if len(started) != 1 || started[0].RoundOrigin != reviewRoundOriginConsolidated {
		t.Errorf("started = %+v, want one consolidated round", started)
	}
	if rows := conflictArmRequestRows(t, f); len(rows) != 1 || !rows[0].FirstRound || rows[0].ConflictResolutionSequence != 0 {
		t.Errorf("request rows = %+v, want the first-round row", rows)
	}
}

// TestRerunReview_ConflictRowOlderThanLatestRoundRefusesAsToday (D4): a
// conflict row at H1, then a later 2-verdict round at H2 with no fix-up
// trigger, refuses exactly as today.
//
// COUNTERFACTUAL: replace the "nothing started after C" check with true → the
// arm fires (H2 differs from H1) → 200 → RED.
func TestRerunReview_ConflictRowOlderThanLatestRoundRefusesAsToday(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	seedConflictArmPushed(t, f, nil)
	seedVerdictRound(t, f, reviewRoundOriginFixupPush, "laterhead2")
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if code, _ := rerunErr(t, rec); rec.Code != http.StatusConflict || code != rerunCodeRoundHasVerdict {
		t.Fatalf("status %d code %q, want 409 %s:\n%s", rec.Code, code, rerunCodeRoundHasVerdict, rec.Body.String())
	}
	if rows := conflictArmRequestRows(t, f); len(rows) != 0 {
		t.Errorf("request rows = %d, want 0", len(rows))
	}
}

// TestRerunReview_ConflictHeadRoundBeforeRowFallsThrough isolates the
// same-head check: a 2-verdict round at (stage, H1) sequenced BEFORE C (built
// by construction; unreachable in production), nothing started after C.
//
// COUNTERFACTUAL: replace the same-head check with true → the arm fires →
// 200 → RED.
func TestRerunReview_ConflictHeadRoundBeforeRowFallsThrough(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	seedVerdictRound(t, f, reviewRoundOriginConflictResolution, conflictArmMergeHead)
	seedConflictArmPushed(t, f, nil)
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if code, _ := rerunErr(t, rec); rec.Code != http.StatusConflict || code != rerunCodeRoundHasVerdict {
		t.Fatalf("status %d code %q, want 409 %s:\n%s", rec.Code, code, rerunCodeRoundHasVerdict, rec.Body.String())
	}
}

// TestRerunReview_VerdictlessConflictRoundReRuns: an existing settled
// zero-verdict conflict round is just the latest round, re-run through today's
// ladder from its recorded compare and the artifact's redacted section.
//
// COUNTERFACTUAL: delete conflict_resolution from implementRoundRebuildSlug's
// compare case → 409 review_rerun_ineligible unknown_round_source → RED.
func TestRerunReview_VerdictlessConflictRoundReRuns(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	content, _ := json.Marshal(artifact.ConflictResolutionDiffContent{
		Schema: artifact.ConflictResolutionDiffSchema, HeadSHA: conflictArmMergeHead, BaseSHA: conflictArmPreHead,
		ResolvedPaths: []string{"backend/x.go"}, Patch: "-<<<<<<< HEAD\n+REMERGE-RESOLVED-LINE",
	})
	sv := artifact.ConflictResolutionDiffSchema
	a, err := f.art.Create(context.Background(), artifact.CreateParams{
		StageID: f.implStage.ID, Kind: artifact.KindConflictResolutionDiff, SchemaVersion: &sv, Content: content, ContentHash: "crd-hash",
	})
	if err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	seedConflictArmPushed(t, f, map[string]any{
		"resolved_paths": []string{"backend/x.go"}, "resolution_diff_artifact_id": a.ID.String(),
		"resolution_diff_sha256": "crd-hash", "resolution_diff_bytes": len(content),
	})
	round := f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginConflictResolution, "main", conflictArmMergeHead))
	f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "provider quota exhausted", Authority: planreview.AuthorityAdvisory})

	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	resp := decodeRerunOK(t, rec)
	if resp.RerunOfSequence != round || resp.RoundOrigin != "" {
		t.Errorf("response = %+v, want today's re-run of %d", resp, round)
	}
	f.reviewer.mu.Lock()
	calls := append([]string(nil), f.reviewer.calls...)
	f.reviewer.mu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0], "FULL-DIFF-HUNK") ||
		!strings.Contains(calls[0], "### How the merge conflict was resolved") || !strings.Contains(calls[0], "REMERGE-RESOLVED-LINE") {
		t.Errorf("re-run prompts = %d, want one carrying the full diff and the artifact's resolution section", len(calls))
	}
}

// TestRerunReview_ConflictArmPrecedesVerdictlessPreMergeRound: a settled
// zero-verdict re-runnable round R1 at H0, then a conflict row at H1. The arm
// reviews the merge head rather than re-running R1.
//
// COUNTERFACTUALS: move the arm below today's verdict / eligibility ladder →
// 200 rerun_of R1 → RED. In-flight subtest: place the arm above the in-flight
// refusals → 200 instead of 409 review_round_in_flight → RED.
func TestRerunReview_ConflictArmPrecedesVerdictlessPreMergeRound(t *testing.T) {
	t.Run("settled", func(t *testing.T) {
		f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
		f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginFixupPush, "main", conflictArmPreHead))
		f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "quota", Authority: planreview.AuthorityAdvisory})
		seedConflictArmTrigger(t, f)
		seedConflictArmPushed(t, f, nil)
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		resp := decodeRerunOK(t, rec)
		if resp.RoundOrigin != reviewRoundOriginConflictResolution || resp.HeadSHA != conflictArmMergeHead || resp.RerunOfSequence != 0 {
			t.Errorf("response = %+v, want the merge-head conflict round, not a re-run of R1", resp)
		}
	})
	t.Run("in flight", func(t *testing.T) {
		f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
		f.appendAt(t, f.implStage.ID, beforeBoot, "implement_review_started", advisoryImplementStarted(reviewRoundOriginFixupPush, "main", conflictArmPreHead))
		seedConflictArmTrigger(t, f)
		seedConflictArmPushed(t, f, nil)
		rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
		f.s.waitBackgroundReviews()
		if code, d := rerunErr(t, rec); rec.Code != http.StatusConflict || code != rerunCodeRoundInFlight || d["reason"] != rerunInFlightUnsettled {
			t.Fatalf("status %d code %q reason %v, want 409 %s %s", rec.Code, code, d["reason"], rerunCodeRoundInFlight, rerunInFlightUnsettled)
		}
		if rows := conflictArmRequestRows(t, f); len(rows) != 0 {
			t.Errorf("request rows = %d, want 0", len(rows))
		}
	})
}

// conflictRaceAudit injects an implement_review_started at (stage, merge
// head) immediately BEFORE the review_round_rerun_requested append — the
// automatic dispatch landing between the arm's check and its append — and
// stamps the appended entry's sequence the way the real store does.
type conflictRaceAudit struct {
	*auditFake
	f        *redispatchFixture
	injected int64
}

func (a *conflictRaceAudit) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == categoryReviewRoundRerunRequested && a.injected == 0 {
		b, _ := json.Marshal(advisoryImplementStarted(reviewRoundOriginConflictResolution, "main", conflictArmMergeHead))
		sid := a.f.implStage.ID
		if _, err := a.auditFake.AppendChained(ctx, audit.ChainAppendParams{
			RunID: p.RunID, StageID: &sid, Timestamp: time.Now().UTC(), Category: "implement_review_started", Payload: b,
		}); err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.injected = int64(len(a.appended))
		a.mu.Unlock()
	}
	e, err := a.auditFake.AppendChained(ctx, p)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	e.Sequence = int64(len(a.appended))
	a.mu.Unlock()
	return e, nil
}

// TestRerunReview_ConflictArmJoinsConcurrentAutoRound (D4 race): the
// automatic dispatch's round lands between the arm's check and its append;
// the arm's own dispatch dedups on #797 and the arm answers 200 joining it.
//
// COUNTERFACTUAL: bound the post-dispatch read by the request row instead of
// by C → nothing is found → 502 → RED.
func TestRerunReview_ConflictArmJoinsConcurrentAutoRound(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	c := seedConflictArmPushed(t, f, nil)
	race := &conflictRaceAudit{auditFake: f.au, f: f}
	f.s.cfg.AuditRepo = race
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	resp := decodeRerunOK(t, rec)
	if race.injected == 0 || resp.NewRoundSequence != race.injected || !resp.RoundAlreadyStarted {
		t.Errorf("response = %+v, want new_round_sequence %d with round_already_started", resp, race.injected)
	}
	if started, _ := startedAfter(t, f.au, f.runRow.ID, "implement_review_started", c); len(started) != 1 {
		t.Errorf("rounds at the merge head = %d, want exactly 1", len(started))
	}
}

// TestRerunReview_ConflictArmRefusals: one subtest per rung, each on an
// otherwise eligible fixture, each reading the chain for ZERO request rows.
//
// COUNTERFACTUAL: delete a rung → its fixture reaches the append and writes
// the request row → RED.
func TestRerunReview_ConflictArmRefusals(t *testing.T) {
	cases := []struct {
		name       string
		opts       redispatchFixtureOpts
		noForge    bool
		noTrigger  bool
		after      func(t *testing.T, f *redispatchFixture)
		wantReason string
	}{
		{name: "reviewer unwired", opts: redispatchFixtureOpts{reviewerUnwired: true}, wantReason: redispatchSlugReviewerUnwired},
		{name: "no agent reviewers", opts: redispatchFixtureOpts{spec: specRedispatchNoReviewers}, wantReason: rerunSlugNoAgentReviewers},
		{name: "gating authority", opts: redispatchFixtureOpts{spec: specRerunGatingImplement}, wantReason: redispatchSlugGatingAuthority},
		{name: "superseded by fixup", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryStageFixupTriggered, map[string]any{"stage_id": f.implStage.ID.String()})
		}, wantReason: redispatchSlugSupersededByFixup},
		// E8: a head-recording row after C names another head — the PR no
		// longer carries C's head.
		{name: "E8 branch_rebased after C", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchRebased, map[string]any{"new_head_sha": "rebasedhead"})
		}, wantReason: rerunSlugConflictHeadMoved},
		{name: "E8 branch_reset after C", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchReset, map[string]any{"reset_to_sha": "resethead", "prior_head_sha": conflictArmMergeHead})
		}, wantReason: rerunSlugConflictHeadMoved},
		{name: "E8 acceptance_scenarios_pushed after C", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, "acceptance_scenarios_pushed", map[string]any{"head_sha": "scenariohead"})
		}, wantReason: rerunSlugConflictHeadMoved},
		{name: "E8 operator_commit_vouched after C", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": "vouchedhead"})
		}, wantReason: rerunSlugConflictHeadMoved},
		{name: "E8 moved after an up-to-date rebase", after: func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchRebased, map[string]any{
				"prior_head_sha": conflictArmMergeHead, "new_head_sha": conflictArmMergeHead, "already_up_to_date": true})
			f.appendAt(t, f.implStage.ID, beforeBoot, "child_pushed", map[string]any{"head_sha": "childhead"})
		}, wantReason: rerunSlugConflictHeadMoved},
		{name: "implement stage terminal", opts: redispatchFixtureOpts{implStageState: run.StageStateFailed}, wantReason: redispatchSlugImplementStageTerminal},
		{name: "advanced past review", opts: redispatchFixtureOpts{reviewStageState: run.StageStateSucceeded}, wantReason: redispatchSlugAdvancedPastReview},
		{name: "conflict base unresolved", noTrigger: true, wantReason: conflictResolutionSlugBaseUnknown},
		{name: "forge compare unavailable", noForge: true, wantReason: redispatchSlugForgeCompareUnavail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, paths := newConflictArmFixture(t, tc.opts, tc.noForge)
			if !tc.noTrigger {
				seedConflictArmTrigger(t, f)
			}
			c := seedConflictArmPushed(t, f, nil)
			if tc.after != nil {
				tc.after(t, f)
			}
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			code, d := rerunErr(t, rec)
			if rec.Code != http.StatusConflict || code != rerunCodeIneligible || d["reason"] != tc.wantReason {
				t.Fatalf("status %d code %q reason %v, want 409 %s %s:\n%s", rec.Code, code, d["reason"], rerunCodeIneligible, tc.wantReason, rec.Body.String())
			}
			if d["head_sha"] != conflictArmMergeHead || d["conflict_resolution_sequence"] != float64(c) {
				t.Errorf("details = %v, want head_sha %s and conflict_resolution_sequence %d", d, conflictArmMergeHead, c)
			}
			assertNothingRerun(t, f, 0)
			if p := paths(); len(p) != 0 {
				t.Errorf("compare calls = %v, want none", p)
			}
		})
	}
}

// TestRerunReview_ConflictArmHeadUnmovedRowsStillFire (E8): a head-recording
// row after C that still names C's head moves nothing, so the arm starts the
// round. An already-up-to-date rebase check keeps new_head_sha equal to the
// prior head; a vouch of the merge head records the same head.
//
// COUNTERFACTUAL: refuse on ANY head-recording row after C (the category-only
// rung) → 409 conflict_head_moved → RED.
func TestRerunReview_ConflictArmHeadUnmovedRowsStillFire(t *testing.T) {
	cases := map[string]func(t *testing.T, f *redispatchFixture){
		"already up-to-date rebase": func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchRebased, map[string]any{
				"prior_head_sha": conflictArmMergeHead, "new_head_sha": conflictArmMergeHead, "already_up_to_date": true})
		},
		"vouch of the merge head": func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryOperatorCommitVouched, map[string]any{"vouched_sha": conflictArmMergeHead})
		},
		"reset back to the merge head": func(t *testing.T, f *redispatchFixture) {
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchRebased, map[string]any{"new_head_sha": "rebasedhead"})
			f.appendAt(t, f.implStage.ID, beforeBoot, CategoryBranchReset, map[string]any{"reset_to_sha": conflictArmMergeHead, "prior_head_sha": "rebasedhead"})
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
			seedConflictArmTrigger(t, f)
			seedConflictArmPushed(t, f, nil)
			after(t, f)
			rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
			f.s.waitBackgroundReviews()
			if resp := decodeRerunOK(t, rec); resp.RoundOrigin != reviewRoundOriginConflictResolution || resp.HeadSHA != conflictArmMergeHead {
				t.Errorf("response = %+v, want a conflict_resolution round at %s", resp, conflictArmMergeHead)
			}
		})
	}
}

// TestRerunReview_DocsOnlySkipThenRerunStartsRound: after a docs-only skip,
// the operator's re-run still starts a conflict round — the arm ignores the
// docs_only class because the operator asked.
//
// COUNTERFACTUAL: make the arm refuse when a resolution_docs_only skip row
// exists → 409 → RED.
func TestRerunReview_DocsOnlySkipThenRerunStartsRound(t *testing.T) {
	f, _ := newConflictArmFixture(t, redispatchFixtureOpts{}, false)
	seedConflictArmTrigger(t, f)
	seedConflictArmPushed(t, f, map[string]any{"resolved_paths": []string{"docs/a.md"}, "resolution_diff_unavailable": conflictResolutionDiffStoreFailed})
	f.appendAt(t, f.implStage.ID, beforeBoot, CategoryConflictResolutionReviewSkipped, map[string]any{
		"head_sha": conflictArmMergeHead, "reason": conflictResolutionSkipDocsOnly, "resolved_paths": []string{"docs/a.md"},
	})
	rec := postRerun(t, f.s, f.runRow.ID.String(), rerunOperator())
	f.s.waitBackgroundReviews()
	if resp := decodeRerunOK(t, rec); resp.RoundOrigin != reviewRoundOriginConflictResolution || resp.NewRoundSequence == 0 {
		t.Errorf("response = %+v, want a conflict_resolution round", resp)
	}
}

func TestRerunReview_ParentScope(t *testing.T) {
	for _, name := range []string{"resolved", "original_head_unknown"} {
		t.Run(name, func(t *testing.T) {
			f, g, row := parentScopeFixture(t, []string{"fresh.go"}, []string{"missing.go"})
			g.spans[scopeNet] = scopeCompare("fresh.go")
			pl := recordedScopeRound()
			reason := ""
			if name == "original_head_unknown" {
				pl.ReviewedHead.Status, pl.ReviewedHead.UnknownReason, pl.ReviewedHead.SHA = "head_unknown", "compare_commits_truncated", ""
				reason = "parent_round_unresolved"
			}
			f.appendRow(nil, lineageIntegrationLedgerCategory, row)
			f.appendRow(&f.impl.ID, "implement_review_started", pl)
			seq := int64(len(f.au.appended))
			f.appendRow(&f.impl.ID, "implement_review_failed", planreview.ReviewFailedPayload{Reason: "provider quota exhausted", Authority: planreview.AuthorityAdvisory})
			rec := postRerun(t, f.s, f.parent.ID.String(), rerunOperator())
			if rec.Code != http.StatusOK {
				t.Fatalf("rerun %d %s", rec.Code, rec.Body)
			}
			text, rh := checkParentScope(t, f, fanInHead, reason, nil, []string{"missing.go"})
			starts, _ := startedAfter(t, f.au, f.parent.ID, "implement_review_started", seq)
			if len(starts) != 1 || starts[0].RerunOf != seq || starts[0].RedispatchOf != 0 || rh.Status != pl.ReviewedHead.Status || rh.SHA != pl.ReviewedHead.SHA || rh.UnknownReason != pl.ReviewedHead.UnknownReason || strings.Join(rh.Files, ",") != "fresh.go" || !strings.Contains(text, "hunk-fresh.go") {
				t.Errorf("lineage or proof lost: %+v %+v", starts, rh)
			}
			g.checkReads(t, scopeNet)
		})
	}
}
